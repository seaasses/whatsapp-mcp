package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"flag"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"path/filepath"
	"sync"
	"syscall"
	"time"

	"go.mau.fi/whatsmeow"
	waProto "go.mau.fi/whatsmeow/binary/proto"
)

// Database handler for storing message history
type MessageStore struct {
	db              *sql.DB
	dir             string
	transcriptQueue chan struct{}
	writeMu         sync.Mutex
}

// Initialize message store
func NewMessageStore(dir string) (*MessageStore, error) {
	// Create directory for database if it doesn't exist
	if err := os.MkdirAll(dir, 0700); err != nil {
		return nil, fmt.Errorf("failed to create store directory: %v", err)
	}

	// Open SQLite database for messages
	dsn, err := sqliteURL(dir, "messages.db", url.Values{"_foreign_keys": {"on"}, "_busy_timeout": {"5000"}, "_journal_mode": {"WAL"}})
	if err != nil {
		return nil, err
	}
	db, err := sql.Open("whatsapp_history", dsn)
	if err != nil {
		return nil, fmt.Errorf("failed to open message database: %v", err)
	}

	// Create tables if they don't exist
	_, err = db.Exec(`
		CREATE TABLE IF NOT EXISTS chats (
			jid TEXT PRIMARY KEY,
			name TEXT,
			last_message_time TIMESTAMP
		);
		
		CREATE TABLE IF NOT EXISTS messages (
			id TEXT,
			chat_jid TEXT,
			sender TEXT,
			content TEXT,
			timestamp TIMESTAMP,
			is_from_me BOOLEAN,
			media_type TEXT,
			filename TEXT,
			url TEXT,
			media_key BLOB,
			file_sha256 BLOB,
			file_enc_sha256 BLOB,
			file_length INTEGER,
			PRIMARY KEY (id, chat_jid),
			FOREIGN KEY (chat_jid) REFERENCES chats(jid)
		);
	`)
	if err != nil {
		db.Close()
		return nil, fmt.Errorf("failed to create tables: %v", err)
	}

	store := &MessageStore{db: db, dir: dir, transcriptQueue: make(chan struct{}, 1)}
	if err := store.initContextSchema(); err != nil {
		db.Close()
		return nil, err
	}
	if _, err := db.Exec(transcriptSchema + ";" + outgoingSchema + contactSchema + backfillSchema + agentSchema); err != nil {
		db.Close()
		return nil, fmt.Errorf("initialize audio transcripts: %w", err)
	}
	if _, err = db.Exec(`INSERT OR IGNORE INTO lifetime(chat_jid,id,expires)
 SELECT x.chat_jid,x.id,CASE WHEN json_extract(x.metadata_json,'$.is_view_once') THEN 0 ELSE unixepoch(m.timestamp)+json_extract(x.metadata_json,'$.expiration_seconds') END
 FROM message_metadata x JOIN messages m ON m.chat_jid=x.chat_jid AND m.id=x.id
 WHERE json_extract(x.metadata_json,'$.is_view_once') OR json_extract(x.metadata_json,'$.expiration_seconds')>0`); err != nil {
		db.Close()
		return nil, err
	}
	return store, nil
}

// Close the database connection
func (store *MessageStore) Close() error {
	return store.db.Close()
}

// Store a chat in the database
func (store *MessageStore) StoreChat(jid, name string, lastMessageTime time.Time) error {
	return storeChat(store.db, jid, name, lastMessageTime)
}
func storeChat(db interface {
	Exec(string, ...any) (sql.Result, error)
}, jid, name string, lastMessageTime time.Time) error {
	_, err := db.Exec(
		`INSERT INTO chats (jid, name, last_message_time) VALUES (?, ?, ?)
		ON CONFLICT(jid) DO UPDATE SET name=CASE WHEN chats.jid LIKE '%@g.us' OR chats.name='' OR chats.name IS NULL OR chats.name=substr(chats.jid,1,instr(chats.jid,'@')-1) THEN coalesce(nullif(excluded.name,''),chats.name) ELSE chats.name END,
		last_message_time=CASE WHEN julianday(chats.last_message_time) > julianday(excluded.last_message_time) THEN chats.last_message_time ELSE excluded.last_message_time END`,
		jid, name, lastMessageTime,
	)
	return err
}

// Store a message in the database
func (store *MessageStore) StoreMessage(id, chatJID, sender, content string, timestamp time.Time, isFromMe bool,
	mediaType, filename, url string, mediaKey, fileSHA256, fileEncSHA256 []byte, fileLength uint64) error {
	// Only store if there's actual content or media
	if content == "" && mediaType == "" {
		return nil
	}

	_, err := store.db.Exec(
		`INSERT OR REPLACE INTO messages 
		(id, chat_jid, sender, content, timestamp, is_from_me, media_type, filename, url, media_key, file_sha256, file_enc_sha256, file_length) 
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		id, chatJID, sender, content, timestamp, isFromMe, mediaType, filename, url, mediaKey, fileSHA256, fileEncSHA256, fileLength,
	)
	return err
}

// Extract text content from a message
func extractTextContent(msg *waProto.Message) string {
	msg, _, _ = unwrapMessage(msg)
	if msg == nil {
		return ""
	}

	if e := msg.GetEventMessage(); e != nil {
		return e.GetName() + " " + e.GetDescription()
	}
	if img := msg.GetImageMessage(); img != nil {
		return img.GetCaption()
	}
	if video := msg.GetVideoMessage(); video != nil {
		return video.GetCaption()
	}
	if doc := msg.GetDocumentMessage(); doc != nil {
		return doc.GetCaption()
	}
	if response := msg.GetButtonsResponseMessage(); response != nil {
		return response.GetSelectedDisplayText()
	}
	if response := msg.GetTemplateButtonReplyMessage(); response != nil {
		return response.GetSelectedDisplayText()
	}
	if response := msg.GetListResponseMessage(); response != nil {
		return response.GetTitle()
	}
	if contact := msg.GetContactMessage(); contact != nil {
		return contact.GetDisplayName()
	}
	if location := msg.GetLocationMessage(); location != nil {
		return location.GetName() + " " + location.GetAddress()
	}
	for _, poll := range []*waProto.PollCreationMessage{msg.GetPollCreationMessage(), msg.GetPollCreationMessageV2(), msg.GetPollCreationMessageV3()} {
		if poll != nil {
			return poll.GetName()
		}
	}

	// Try to get text content
	if text := msg.GetConversation(); text != "" {
		return text
	} else if extendedText := msg.GetExtendedTextMessage(); extendedText != nil {
		return extendedText.GetText()
	}

	// Business messages that carry their text inside a structured shape:
	// authentication/marketing templates (a login code), interactive
	// messages (a WhatsApp Flow launch button), reply buttons and lists.
	// Stored as their visible text so a search finds them.
	if template := msg.GetTemplateMessage(); template != nil {
		if hydrated := template.GetHydratedTemplate(); hydrated != nil {
			text := "[template] " + hydrated.GetHydratedContentText()
			for _, button := range hydrated.GetHydratedButtons() {
				if url := button.GetUrlButton(); url != nil {
					text += " [url " + url.GetDisplayText() + " " + url.GetURL() + "]"
				} else if reply := button.GetQuickReplyButton(); reply != nil {
					text += " [reply " + reply.GetDisplayText() + "]"
				}
			}
			return text
		}
	}
	// Unwrapped containers: the wrapped message decides.
	for _, wrapped := range []*waProto.FutureProofMessage{
		msg.GetEphemeralMessage(), msg.GetViewOnceMessage(), msg.GetViewOnceMessageV2(),
	} {
		if wrapped != nil && wrapped.GetMessage() != nil {
			if text := extractTextContent(wrapped.GetMessage()); text != "" {
				return text
			}
		}
	}
	if interactive := msg.GetInteractiveMessage(); interactive != nil {
		text := "[interactive]"
		if header := interactive.GetHeader(); header != nil && header.GetTitle() != "" {
			text += " " + header.GetTitle()
		}
		if body := interactive.GetBody(); body != nil && body.GetText() != "" {
			text += " " + body.GetText()
		}
		if footer := interactive.GetFooter(); footer != nil && footer.GetText() != "" {
			text += " " + footer.GetText()
		}
		if flow := interactive.GetNativeFlowMessage(); flow != nil {
			for _, button := range flow.GetButtons() {
				text += " [button " + button.GetName() + " " + button.GetButtonParamsJSON() + "]"
			}
		}
		return text
	}
	if buttons := msg.GetButtonsMessage(); buttons != nil && buttons.GetContentText() != "" {
		return "[buttons] " + buttons.GetContentText()
	}
	if list := msg.GetListMessage(); list != nil && list.GetDescription() != "" {
		return "[list] " + list.GetDescription()
	}

	// For now, we're ignoring other non-text messages
	return ""
}

// Extract media info from a message
func extractMediaInfo(msg *waProto.Message) (mediaType string, filename string, url string, mediaKey []byte, fileSHA256 []byte, fileEncSHA256 []byte, fileLength uint64) {
	msg, _, _ = unwrapMessage(msg)
	if msg == nil {
		return "", "", "", nil, nil, nil, 0
	}

	// Check for image message
	if img := msg.GetImageMessage(); img != nil {
		return "image", mediaCacheName("image", "", img.GetFileSHA256()),
			img.GetURL(), img.GetMediaKey(), img.GetFileSHA256(), img.GetFileEncSHA256(), img.GetFileLength()
	}

	// Check for video message
	if vid := msg.GetVideoMessage(); vid != nil {
		return "video", mediaCacheName("video", "", vid.GetFileSHA256()),
			vid.GetURL(), vid.GetMediaKey(), vid.GetFileSHA256(), vid.GetFileEncSHA256(), vid.GetFileLength()
	}

	// Check for audio message
	if aud := msg.GetAudioMessage(); aud != nil {
		return "audio", mediaCacheName("audio", "", aud.GetFileSHA256()),
			aud.GetURL(), aud.GetMediaKey(), aud.GetFileSHA256(), aud.GetFileEncSHA256(), aud.GetFileLength()
	}

	if sticker := msg.GetStickerMessage(); sticker != nil {
		return "sticker", mediaCacheName("sticker", "", sticker.GetFileSHA256()),
			sticker.GetURL(), sticker.GetMediaKey(), sticker.GetFileSHA256(), sticker.GetFileEncSHA256(), sticker.GetFileLength()
	}

	// Check for document message
	if doc := msg.GetDocumentMessage(); doc != nil {
		filename := doc.GetFileName()
		if filename == "" {
			filename = mediaCacheName("document", "", doc.GetFileSHA256())
		}
		return "document", filename,
			doc.GetURL(), doc.GetMediaKey(), doc.GetFileSHA256(), doc.GetFileEncSHA256(), doc.GetFileLength()
	}

	return "", "", "", nil, nil, nil, 0
}

// DownloadMediaRequest represents the request body for the download media API
type DownloadMediaRequest struct {
	MessageID string `json:"message_id"`
	ChatJID   string `json:"chat_jid"`
}

// DownloadMediaResponse represents the response for the download media API
type DownloadMediaResponse struct {
	Success  bool   `json:"success"`
	Message  string `json:"message"`
	Filename string `json:"filename,omitempty"`
	Path     string `json:"path,omitempty"`
}

// Get media info from the database
func (store *MessageStore) GetMediaInfo(id, chatJID string) (string, string, string, []byte, []byte, []byte, uint64, error) {
	var mediaType, filename, url string
	var mediaKey, fileSHA256, fileEncSHA256 []byte
	var fileLength uint64

	err := store.db.QueryRow(
		"SELECT coalesce(media_type, ''), coalesce(filename, ''), coalesce(url, ''), media_key, file_sha256, file_enc_sha256, coalesce(file_length, 0) FROM messages WHERE rowid=(SELECT source_rowid FROM visible_messages WHERE id = ? AND chat_jid = ?)",
		id, chatJID,
	).Scan(&mediaType, &filename, &url, &mediaKey, &fileSHA256, &fileEncSHA256, &fileLength)

	return mediaType, filename, url, mediaKey, fileSHA256, fileEncSHA256, fileLength, err
}

// MediaDownloader implements the whatsmeow.DownloadableMessage interface
type MediaDownloader struct {
	URL           string
	DirectPath    string
	MediaKey      []byte
	FileLength    uint64
	FileSHA256    []byte
	FileEncSHA256 []byte
	MediaType     whatsmeow.MediaType
}

// GetDirectPath implements the DownloadableMessage interface
func (d *MediaDownloader) GetDirectPath() string {
	return d.DirectPath
}

// GetURL implements the DownloadableMessage interface
func (d *MediaDownloader) GetURL() string {
	return d.URL
}

// GetMediaKey implements the DownloadableMessage interface
func (d *MediaDownloader) GetMediaKey() []byte {
	return d.MediaKey
}

// GetFileLength implements the DownloadableMessage interface
func (d *MediaDownloader) GetFileLength() uint64 {
	return d.FileLength
}

// GetFileSHA256 implements the DownloadableMessage interface
func (d *MediaDownloader) GetFileSHA256() []byte {
	return d.FileSHA256
}

// GetFileEncSHA256 implements the DownloadableMessage interface
func (d *MediaDownloader) GetFileEncSHA256() []byte {
	return d.FileEncSHA256
}

// GetMediaType implements the DownloadableMessage interface
func (d *MediaDownloader) GetMediaType() whatsmeow.MediaType {
	return d.MediaType
}

func downloadMedia(ctx context.Context, client *whatsmeow.Client, messageStore *MessageStore, messageID, chatJID string) (string, string, string, error) {
	mediaType, filename, url, mediaKey, fileSHA256, fileEncSHA256, fileLength, err := messageStore.GetMediaInfo(messageID, chatJID)
	if err != nil {
		return "", "", "", fmt.Errorf("failed to find message: %w", err)
	}
	if mediaType == "" {
		return "", "", "", fmt.Errorf("not a media message")
	}

	path, err := cachedMedia(messageStore.dir, chatJID, mediaType, filename, fileSHA256, fileLength, func() ([]byte, error) {
		if url == "" || len(mediaKey) == 0 || len(fileEncSHA256) == 0 || fileLength == 0 {
			return nil, fmt.Errorf("incomplete media information for download")
		}
		// Extract direct path from URL
		directPath := extractDirectPathFromURL(url)

		// Create a downloader that implements DownloadableMessage
		var waMediaType whatsmeow.MediaType
		switch mediaType {
		case "image", "sticker":
			waMediaType = whatsmeow.MediaImage
		case "video":
			waMediaType = whatsmeow.MediaVideo
		case "audio":
			waMediaType = whatsmeow.MediaAudio
		case "document":
			waMediaType = whatsmeow.MediaDocument
		default:
			return nil, fmt.Errorf("unsupported media type: %s", mediaType)
		}

		downloader := &MediaDownloader{
			URL:           url,
			DirectPath:    directPath,
			MediaKey:      mediaKey,
			FileLength:    fileLength,
			FileSHA256:    fileSHA256,
			FileEncSHA256: fileEncSHA256,
			MediaType:     waMediaType,
		}
		return client.Download(ctx, downloader)
	})
	if err != nil {
		return "", "", "", err
	}
	return mediaType, path, fmt.Sprintf("%x", fileSHA256), nil
}

// Extract direct path from a WhatsApp media URL
func extractDirectPathFromURL(mediaURL string) string {
	parsed, err := url.Parse(mediaURL)
	if err != nil {
		return ""
	}
	// whatsmeow supplies the media host. Preserve the escaped path and signed
	// query exactly: removing the authorization parameters causes HTTP 403.
	return parsed.RequestURI()
}

// Start a REST API server to expose the WhatsApp client functionality
func accountRESTHandler(account *bridgeMCP) http.Handler {
	mux := http.NewServeMux()
	// Handler for sending messages
	mux.HandleFunc("/api/send", func(w http.ResponseWriter, r *http.Request) {
		// Only allow POST requests
		if r.Method != http.MethodPost {
			http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
			return
		}

		var req SendMessageRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, "Invalid request format", http.StatusBadRequest)
			return
		}

		result, err := account.send(r.Context(), req)
		w.Header().Set("Content-Type", "application/json")
		if err != nil {
			w.WriteHeader(http.StatusBadRequest)
			result = object{"success": false, "message": err.Error()}
		} else if result["success"] != true {
			w.WriteHeader(http.StatusBadGateway)
		}
		json.NewEncoder(w).Encode(result)
	})

	// Handler for downloading media
	mux.HandleFunc("/api/download", func(w http.ResponseWriter, r *http.Request) {
		// Only allow POST requests
		if r.Method != http.MethodPost {
			http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
			return
		}

		// Parse the request body
		var req DownloadMediaRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, "Invalid request format", http.StatusBadRequest)
			return
		}

		// Validate request
		if req.MessageID == "" || req.ChatJID == "" {
			http.Error(w, "Message ID and Chat JID are required", http.StatusBadRequest)
			return
		}

		// Download the media
		mediaType, path, _, err := downloadMedia(r.Context(), account.session.Load().client, account.store, req.MessageID, req.ChatJID)

		// Set response headers
		w.Header().Set("Content-Type", "application/json")

		// Handle download result
		if err != nil {
			w.WriteHeader(http.StatusInternalServerError)
			json.NewEncoder(w).Encode(DownloadMediaResponse{
				Success: false,
				Message: fmt.Sprintf("Failed to download media: %v", err),
			})
			return
		}

		// Send successful response
		json.NewEncoder(w).Encode(DownloadMediaResponse{
			Success:  true,
			Message:  fmt.Sprintf("Successfully downloaded %s media", mediaType),
			Filename: filepath.Base(path),
			Path:     path,
		})
	})

	// On-demand history: asks the primary device for `count` messages older than
	// the oldest one stored for `chat` (only among those stored after `after`, a
	// "YYYY-MM-DD hh:mm:ss" bound, to fill a gap). The answer arrives later as an
	// ON_DEMAND HistorySync event and is stored by handleHistorySync.
	mux.HandleFunc("/api/backfill", func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		req := backfillRequest{Chat: q.Get("chat"), After: q.Get("after"), RequestID: q.Get("request_id")}
		if q.Get("count") != "" {
			if _, err := fmt.Sscanf(q.Get("count"), "%d", &req.Count); err != nil {
				http.Error(w, "invalid count", 400)
				return
			}
		}
		result, err := account.backfill(r.Context(), req)
		if err != nil {
			http.Error(w, err.Error(), 400)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(result)
	})

	// Joined groups, optionally only those with a participant whose phone number
	// or LID user part equals `member`.
	mux.HandleFunc("/api/groups", func(w http.ResponseWriter, r *http.Request) {
		member := r.URL.Query().Get("member")
		groups, err := account.session.Load().client.GetJoinedGroups(r.Context())
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadGateway)
			return
		}
		type out struct {
			JID          string `json:"jid"`
			Name         string `json:"name"`
			Participants int    `json:"participants"`
		}
		res := []out{}
		for _, g := range groups {
			match := member == ""
			for _, p := range g.Participants {
				if p.JID.User == member || p.PhoneNumber.User == member || p.LID.User == member {
					match = true
					break
				}
			}
			if match {
				res = append(res, out{g.JID.String(), g.Name, len(g.Participants)})
			}
		}
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(res)
	})

	return mux
}

func startRESTServer(configured *accounts, port int) (*http.Server, error) {
	mux := http.NewServeMux()
	mux.Handle("/mcp", mcpHandler(configured))
	mux.HandleFunc("GET /pair/{token}", configured.connections.serveQR)
	mux.HandleFunc("/api/", func(w http.ResponseWriter, r *http.Request) {
		if os.Getenv("WA_DELEGATION_FILE") != "" || r.Header.Get("Origin") != "" || (r.Host != "127.0.0.1:8080" && r.Host != "localhost:8080") {
			http.Error(w, "Local clients only", http.StatusForbidden)
			return
		}
		r.Body = http.MaxBytesReader(w, r.Body, 1<<20)
		config, account, err := configured.selectAccount(r.Context(), r.URL.Query().Get("account"))
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		configured.prepareAccount(r.Context(), config, account)
		if r.Context().Err() == nil {
			account.rest.ServeHTTP(w, r)
		}
	})
	serverAddr := fmt.Sprintf("127.0.0.1:%d", port)
	listener, err := net.Listen("tcp", serverAddr)
	if err != nil {
		return nil, err
	}
	server := &http.Server{Handler: mux, ReadHeaderTimeout: 10 * time.Second}
	fmt.Printf("Starting REST and MCP server on %s...\n", serverAddr)
	go func() {
		if err := server.Serve(listener); err != nil && err != http.ErrServerClosed {
			fmt.Printf("HTTP server error: %v\n", err)
		}
	}()
	return server, nil
}

func main() {
	pairOnly := flag.Bool("pair", false, "pair interactively and exit once the session is stored")
	pairAlias := flag.String("account", "", "account alias to use with --pair")
	requirePaired := flag.Bool("require-paired", false, "start without interactive pairing")
	addAlias := flag.String("add-account", "", "register a new account alias and exit")
	flag.Parse()
	if (*pairOnly && *requirePaired) || (!*pairOnly && *pairAlias != "") ||
		(*addAlias != "" && (*pairOnly || *requirePaired)) {
		fmt.Fprintln(os.Stderr, "Use --add-account, --pair (optionally with --account), or --require-paired.")
		os.Exit(2)
	}
	if err := runBridge(*pairOnly, *pairAlias, *addAlias); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func runBridge(pairOnly bool, pairAlias, addAlias string) error {
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	registry, err := openAccountRegistry(ctx, "account-stores", os.Getenv("WA_PRIMARY_ALIAS"), os.Getenv("WA_ACCOUNTS"))
	if err != nil {
		return fmt.Errorf("open account registry: %w", err)
	}
	defer registry.db.Close()
	if addAlias != "" {
		if _, err := registry.add(ctx, addAlias); err != nil {
			return err
		}
		fmt.Printf("Account %q registered. Pair it with --pair --account %s.\n", addAlias, addAlias)
		return nil
	}
	configs, err := registry.list(ctx)
	if err != nil {
		return err
	}
	if pairOnly {
		config, err := chooseAccount(configs, pairAlias)
		if err != nil {
			return err
		}
		return pairAccountFromTerminal(ctx, registry, config)
	}
	configured := &accounts{ctx: ctx, registry: registry, running: map[string]*bridgeMCP{}}
	configured.connections = newReconnectManager(ctx, configured.reconnect)
	defer configured.close()
	defer configured.connections.close()

	directories := map[string]string{}
	for _, config := range configs {
		if err := os.MkdirAll(config.dir, 0700); err != nil {
			return err
		}
		dir, err := filepath.EvalSymlinks(config.dir)
		if err != nil {
			return err
		}
		dir, err = filepath.Abs(dir)
		if err != nil {
			return err
		}
		if other := directories[dir]; other != "" {
			return fmt.Errorf("accounts %q and %q point to the same store", other, config.alias)
		}
		directories[dir] = config.alias
		if _, err := configured.loadAccount(ctx, config); err != nil {
			return fmt.Errorf("load account %s: %w", config.alias, err)
		}
	}

	server, err := startRESTServer(configured, 8080)
	if err != nil {
		return fmt.Errorf("listen for REST and MCP requests: %w", err)
	}
	defer server.Close()
	if len(configs) == 0 {
		fmt.Println("No WhatsApp accounts registered. Choose an alias and use add_account or --add-account.")
	}
	configured.maintainConnections()
	return nil
}
