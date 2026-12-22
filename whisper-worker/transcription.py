"""Local Whisper worker shared by MCP clients with identical settings."""
import hashlib
import json
import os
from pathlib import Path
import platform
import socket
import subprocess
import sys
import time
import threading

from filelock import FileLock

GIB = 1024**3
SIZES = ("tiny", "base", "small", "large-v3-turbo")


def choose_size(ram, vram=None):
    # GiB available before loading. Keep CPU latency bounded on large machines.
    if ram < 1:
        raise MemoryError("Less than 1 GiB available for Whisper")
    if ram >= 7 and vram is not None and vram >= 5:
        return "large-v3-turbo"
    if ram >= 4 and (vram is None or vram >= 2):
        return "small"
    if ram >= 2 and (vram is None or vram >= 1.25):
        return "base"
    return "tiny"


def accelerator():
    if sys.platform == "darwin" and platform.machine() == "arm64":
        import psutil
        return "mlx", "metal", psutil.virtual_memory().available / GIB
    try:
        import ctranslate2
        if ctranslate2.get_cuda_device_count():
            output = subprocess.check_output(
                ["nvidia-smi", "--query-gpu=memory.free", "--format=csv,noheader,nounits"],
                timeout=5, text=True)
            free = int(output.splitlines()[0]) / 1024
            if free >= 1:
                return "cuda", "cuda", free
    except (ImportError, RuntimeError, ValueError, IndexError, subprocess.SubprocessError, OSError):
        pass
    try:
        import openvino as ov
        core = ov.Core()
        for device in core.available_devices:
            if device.startswith("GPU") and "arc" in core.get_property(device, "FULL_DEVICE_NAME").lower():
                total = core.get_property(device, "GPU_DEVICE_TOTAL_MEM_SIZE")
                return "openvino", device, total * 0.75 / GIB
    except (ImportError, RuntimeError, OSError):
        pass
    return None


def audio_samples(path):
    import av
    import numpy as np
    resampler = av.AudioResampler(format="fltp", layout="mono", rate=16000)
    # Bound the decoded working set, even for long recordings.
    blocks = []
    size = 0
    with av.open(path, options={"protocol_whitelist": "file"}) as source:
        for packet in source.decode(audio=0):
            for frame in resampler.resample(packet):
                block = frame.to_ndarray().ravel()
                blocks.append(block)
                size += block.size
                if size >= 16000 * 300:
                    yield np.concatenate(blocks)
                    blocks.clear()
                    size = 0
        blocks.extend(frame.to_ndarray().ravel() for frame in resampler.resample(None))
    if blocks:
        yield np.concatenate(blocks)


def load_model(backend, device, size, language):
    if backend == "openvino":
        import openvino_genai as genai
        from huggingface_hub import snapshot_download
        repo = f"OpenVINO/whisper-{size}-int8-ov"
        patterns = ["*.bin", "*.xml", "*.json"]
        try:
            folder = snapshot_download(repo, allow_patterns=patterns, local_files_only=True)
            if not all((Path(folder) / f"openvino_{name}.bin").exists()
                       for name in ("encoder_model", "decoder_model", "tokenizer", "detokenizer")):
                raise FileNotFoundError()
        except FileNotFoundError:
            folder = snapshot_download(repo, allow_patterns=patterns)
        model = genai.WhisperPipeline(folder, device)
        options = {"language": f"<|{language}|>"} if language else {}
        return lambda samples: str(model.generate(samples, task="transcribe", **options)).strip()
    if backend == "mlx":
        import mlx_whisper
        suffix = "-mlx" if size in ("base", "small") else ""
        repo = f"mlx-community/whisper-{size}{suffix}"
        return lambda samples: mlx_whisper.transcribe(
            samples, path_or_hf_repo=repo, language=language, verbose=None)["text"].strip()

    from faster_whisper import WhisperModel
    model = WhisperModel(size, device=device, compute_type="int8" if device == "cpu" else "auto")
    def recognize(samples):
        segments, _ = model.transcribe(samples, language=language, beam_size=3)
        return "".join(segment.text for segment in segments).strip()
    return recognize


class Engine:
    def __init__(self, cpu_only=False):
        self.recognize = None
        self.gpu = None if cpu_only else accelerator()
        self.cpu = ("cpu", "cpu", None)
        if self.gpu and self.gpu[0] == "openvino":
            self.cpu = ("openvino", "CPU", None)
        self.language = os.getenv("WHISPER_LANGUAGE", "pt")
        if self.language == "auto":
            self.language = None

    def run(self, path):
        parts = []
        result = None
        for samples in audio_samples(path):
            result = self.run_chunk(samples)
            parts.append(result["transcription"])
        if result is None:
            raise ValueError("Empty audio")
        result["transcription"] = " ".join(parts).strip()
        return result

    def run_chunk(self, samples):
        import psutil
        while True:
            backend, device, memory = self.gpu or self.cpu
            try:
                if self.recognize is None:
                    size = os.getenv("WHISPER_MODEL", "auto")
                    if size == "auto":
                        size = choose_size(psutil.virtual_memory().available / GIB, memory)
                    if size not in SIZES:
                        raise ValueError(f"WHISPER_MODEL must be auto or one of {SIZES}")
                    self.size = size
                    self.recognize = load_model(backend, device, size, self.language)
                return {"transcription": self.recognize(samples), "whisper_model": self.size,
                        "whisper_backend": backend, "whisper_device": device}
            except Exception:
                if not self.gpu:
                    if backend != "openvino":
                        raise
                    self.cpu = ("cpu", "cpu", None)
                self.recognize = self.gpu = None


def serve(address, ttl, cpu_only):
    os.environ.setdefault("HF_HUB_DISABLE_XET", "1")
    engine = None
    with socket.socket(socket.AF_UNIX) as server:
        server.bind(address)
        server.listen()
        server.settimeout(10)
        while True:
            try:
                conn, _ = server.accept()
            except TimeoutError:
                return
            with conn:
                conn.settimeout(10)
                try:
                    path = json.loads(conn.makefile("rb").readline(65536))
                    engine = engine or Engine(cpu_only)
                    result = engine.run(path)
                except Exception as exc:
                    result = {"transcription_error": f"{type(exc).__name__}: {str(exc)[:400]}"}
                try:
                    conn.sendall(json.dumps(result).encode() + b"\n")
                except OSError:
                    pass
            if ttl == 0:
                return
            server.settimeout(ttl)


def transcribe(path):
    ttl = int(os.getenv("WHISPER_TTL_SECONDS", "300"))
    if ttl < 0:
        raise ValueError("WHISPER_TTL_SECONDS must be nonnegative")
    settings = (Path(__file__).resolve(), Path(__file__).stat().st_mtime_ns, ttl,
                os.getenv("WHISPER_LANGUAGE"), os.getenv("WHISPER_MODEL"))
    key = hashlib.sha256(str(settings).encode()).hexdigest()[:16]
    folder = Path.home() / ".cache" / "whatsapp-whisper"
    folder.mkdir(parents=True, exist_ok=True, mode=0o700)
    folder.chmod(0o700)
    address = str(folder / key)
    # Serialize callers across MCP sessions, including worker startup and expiry.
    with FileLock(address + ".lock", timeout=900):
        for attempt in range(2):
            with socket.socket(socket.AF_UNIX) as conn:
                conn.settimeout(900)
                try:
                    conn.connect(address)
                except (FileNotFoundError, ConnectionRefusedError):
                    Path(address).unlink(missing_ok=True)
                    proc = subprocess.Popen(
                        [sys.executable, __file__, address, str(ttl), "cpu" if attempt else "auto"],
                        stdin=subprocess.DEVNULL, stdout=subprocess.DEVNULL,
                        stderr=subprocess.DEVNULL, start_new_session=True)
                    threading.Thread(target=proc.wait, daemon=True).start()
                    for _ in range(200):
                        if proc.poll() is not None:
                            raise RuntimeError("Whisper worker failed to start")
                        try:
                            conn.connect(address)
                            break
                        except (FileNotFoundError, ConnectionRefusedError):
                            time.sleep(0.05)
                    else:
                        proc.terminate()
                        raise TimeoutError("Whisper startup timed out")
                try:
                    conn.sendall(json.dumps(str(path)).encode() + b"\n")
                    data = conn.makefile("rb").readline()
                    if data:
                        return json.loads(data)
                except ConnectionError:
                    pass
        raise RuntimeError("Whisper worker stopped unexpectedly")


if __name__ == "__main__":
    if sys.argv[1] == "--file":
        try:
            print(json.dumps(transcribe(sys.argv[2])))
        except Exception as exc:
            print(json.dumps({"transcription_error": str(exc) or type(exc).__name__}))
    else:
        serve(sys.argv[1], int(sys.argv[2]), sys.argv[3] == "cpu")
