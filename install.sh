#!/usr/bin/env bash
set -euo pipefail

usage() {
    echo 'Usage: ./install.sh [--codex]'
    echo 'Install the Linux user service. With --codex, also register the local MCP in Codex.'
}

die() {
    printf 'whatsapp-mcp: %s\n' "$*" >&2
    exit 1
}

configure_codex=false
case "${1:-}" in
    "") ;;
    --codex) configure_codex=true ;;
    -h|--help) usage; exit 0 ;;
    *) usage >&2; exit 2 ;;
esac
(( $# <= 1 )) || die 'Expected at most one option.'

[[ $OSTYPE == linux* && $EUID != 0 ]] || die 'Run this as your regular user on Linux with systemd.'
for command in go uv systemctl curl ss; do
    command -v "$command" >/dev/null || die "Install $command first. See README.md."
done
if $configure_codex; then
    command -v codex >/dev/null || die 'Install Codex first, or rerun without --codex.'
fi
# A shell opened outside the graphical session may lack this variable.
export XDG_RUNTIME_DIR="${XDG_RUNTIME_DIR:-/run/user/$EUID}"
systemctl --user show-environment >/dev/null || die 'The systemd user manager is unavailable. Run this while logged in.'

repo_dir=$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")" && pwd -P)
bridge_dir="$repo_dir/whatsapp-bridge"
link_dir="$HOME/.local/share/whatsapp-mcp"
checkout_link="$link_dir/checkout"
unit_dir="${XDG_CONFIG_HOME:-$HOME/.config}/systemd/user"
service=whatsapp-mcp.service
legacy_service=whatsapp-bridge.service
url=http://127.0.0.1:8080/mcp

if [[ -e $checkout_link || -L $checkout_link ]]; then
    [[ -L $checkout_link && $(readlink -- "$checkout_link") == "$repo_dir" ]] ||
        die "$checkout_link already points at another installation."
fi
if [[ -e $unit_dir/$service || -L $unit_dir/$service ]]; then
    [[ ! -L $unit_dir/$service ]] && cmp -s "$repo_dir/deploy/$service" "$unit_dir/$service" ||
        die "An existing $service differs from the shipped unit. Review it before replacing it."
fi

migrate_legacy=false
if systemctl --user is-active --quiet "$legacy_service"; then
    [[ $(systemctl --user show "$legacy_service" --property=Transient --value) == yes &&
       $(systemctl --user show "$legacy_service" --property=WorkingDirectory --value) == "$bridge_dir" ]] ||
        die "Another $legacy_service is active. Stop it before installing."
    migrate_legacy=true
elif ! systemctl --user is-active --quiet "$service" && [[ -n $(ss -Hln 'sport = :8080') ]]; then
    die 'Port 8080 is in use. Stop the other listener before installing.'
fi

umask 077
uv --directory "$repo_dir/whisper-worker" sync --locked
staged_binary=$(mktemp "$bridge_dir/whatsapp-bridge-bin.install.XXXXXX")
trap 'rm -f -- "$staged_binary"' EXIT
CGO_ENABLED=1 go -C "$bridge_dir" build -o "$staged_binary" .
chmod 0700 "$staged_binary"
mv -f -- "$staged_binary" "$bridge_dir/whatsapp-bridge-bin"

mkdir -p -- "$link_dir" "$unit_dir"
if [[ ! -L $checkout_link ]]; then
    ln -s -- "$repo_dir" "$checkout_link"
fi
install -m 0644 -- "$repo_dir/deploy/$service" "$unit_dir/$service"
systemctl --user daemon-reload
systemctl --user enable "$service"
if $migrate_legacy; then
    systemctl --user stop "$legacy_service"
fi
systemctl --user restart "$service"

for ((attempt = 0; attempt < 20; attempt++)); do
    response=$(curl --silent --fail --max-time 1 --noproxy '*' "$url" \
        -H 'Content-Type: application/json' -H 'Accept: application/json, text/event-stream' \
        --data '{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18","capabilities":{},"clientInfo":{"name":"whatsapp-mcp-install","version":"1"}}}') || response=
    if [[ $response == *'"serverInfo":{"name":"whatsapp"'* ]]; then
        break
    fi
    sleep 1
done
(( attempt < 20 )) || die "Service enabled, but MCP did not answer yet. Check: journalctl --user -u $service -e"

if $configure_codex; then
    current_mcp=$(codex mcp get whatsapp --json 2>/dev/null) || current_mcp=
    if [[ $current_mcp != *"\"url\": \"$url\""* || $current_mcp != *'"enabled": true'* ]]; then
        codex mcp add whatsapp --url "$url"
    fi
fi

printf '\nWhatsApp MCP is listening at %s and starts at login.\n' "$url"
if $configure_codex; then
    echo 'Reopen existing Codex sessions to load the MCP configuration.'
fi
echo 'For a new account, pick an alias in add_account (or --add-account) and follow the pairing steps in README.md.'
