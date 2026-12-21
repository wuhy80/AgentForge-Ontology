"""Loopback-only BGE and Qwen fixtures for the Data semantic integration tests."""
from contextlib import ExitStack
from http.server import BaseHTTPRequestHandler, HTTPServer
import json
import os
from pathlib import Path
import socketserver
import subprocess
import sys
import threading


BGE = "BAAI/bge-small-zh-v1.5"
QWEN = "Qwen/Qwen2.5-0.5B-Instruct"
MAX_BODY = 256 * 1024
START_TIMEOUT = 120


def _weights(root, model):
    directory = root / model.split("/")[-1]
    if not all((directory / name).is_file() for name in
               ("config.json", "tokenizer.json", "tokenizer_config.json", "model.safetensors")):
        raise RuntimeError(f"incomplete offline fixture for {model}")
    return directory.resolve()


def _load(bge, qwen):
    # Only the isolated child imports these optional, CPU-intensive dependencies.
    import torch
    from transformers import AutoModel, AutoModelForCausalLM, AutoTokenizer

    torch.set_num_threads(2)
    options = dict(local_files_only=True, trust_remote_code=False)
    encoder_tokens = AutoTokenizer.from_pretrained(str(bge), **options)
    encoder = AutoModel.from_pretrained(str(bge), use_safetensors=True, **options).eval()
    chat_tokens = AutoTokenizer.from_pretrained(str(qwen), **options)
    chat = AutoModelForCausalLM.from_pretrained(
        str(qwen), dtype=torch.float32, use_safetensors=True, **options).eval()

    @torch.inference_mode()
    def embed(texts):
        inputs = encoder_tokens(texts, padding=True, truncation=False, return_tensors="pt")
        if inputs["input_ids"].shape[1] > 512:
            raise ValueError("embedding token limit")
        vectors = encoder(**inputs).last_hidden_state[:, 0]
        return torch.nn.functional.normalize(vectors, p=2, dim=1).tolist()

    @torch.inference_mode()
    def answer(messages, limit):
        prompt = chat_tokens.apply_chat_template(messages, tokenize=False, add_generation_prompt=True)
        inputs = chat_tokens([prompt], return_tensors="pt")
        size = inputs["input_ids"].shape[1]
        if size > 4096:
            raise ValueError("prompt token limit")
        generated = chat.generate(**inputs, max_new_tokens=limit, do_sample=False, max_time=12)
        tokens = generated[0][size:]
        reason = "stop" if len(tokens) and tokens[-1].item() == chat_tokens.eos_token_id else "length"
        return chat_tokens.decode(tokens, skip_special_tokens=True), reason

    return embed, answer


class _Handler(BaseHTTPRequestHandler):
    timeout = 5

    def log_message(self, *args):
        pass

    def send_error(self, code, *args, **kwargs):
        self.close_connection = True
        self.send_response_only(code)
        self.send_header("Content-Length", "0")
        self.end_headers()

    def do_POST(self):
        known_path = self.path in ("/v1/embeddings", "/v1/chat/completions")
        sizes = self.headers.get_all("Content-Length", [])
        if ("Transfer-Encoding" in self.headers or len(sizes) != 1
                or not sizes[0].isascii() or not sizes[0].isdigit()):
            return self.send_error(400 if known_path else 404)
        if len(sizes[0]) > 6 or int(sizes[0]) > MAX_BODY:
            return self.send_error(413 if known_path else 404)
        try:
            size = int(sizes[0])
            # Closing a Windows socket with unread request bytes may reset
            # the connection before the local client receives the 404.
            raw = self.rfile.read(size)
            if not known_path:
                return self.send_error(404)
            if len(raw) != size:
                return self.send_error(400)
            body = json.loads(raw.decode("utf-8"))
            if not isinstance(body, dict):
                return self.send_error(422)
            result = self.infer(body)
            payload = json.dumps(result, ensure_ascii=False, allow_nan=False).encode("utf-8")
        except TimeoutError:
            return self.send_error(408)
        except (ValueError, RecursionError):
            return self.send_error(422)
        except Exception:
            return self.send_error(500)
        self.send_response(200)
        self.send_header("Content-Type", "application/json")
        self.send_header("Content-Length", str(len(payload)))
        self.end_headers()
        self.wfile.write(payload)

    def infer(self, body):
        if self.path == "/v1/embeddings":
            texts = body.get("input")
            if (body.get("model") != BGE or not isinstance(texts, list) or not 1 <= len(texts) <= 32
                    or not all(isinstance(text, str) and len(text) <= 2048 for text in texts)):
                raise ValueError("invalid embedding request")
            vectors = self.server.embed(texts)
            return {"object": "list", "data": [
                {"index": i, "embedding": vector} for i, vector in enumerate(vectors)]}

        messages = body.get("messages")
        limit = body.get("max_tokens", 256)
        if (body.get("model") != QWEN or body.get("stream", False) is not False
                or type(limit) is not int or limit < 1
                or not isinstance(messages, list) or not 1 <= len(messages) <= 16
                or not all(isinstance(m, dict) and m.get("role") in ("system", "user", "assistant")
                           and isinstance(m.get("content"), str) for m in messages)):
            raise ValueError("invalid chat request")
        content, reason = self.server.answer(messages, min(limit, 256))
        return {"choices": [{"finish_reason": reason, "message": {"role": "assistant", "content": content}}]}


class _Server(HTTPServer):
    # Skip HTTPServer's reverse DNS lookup. Serialize inference on the CPU.
    server_bind = socketserver.TCPServer.server_bind

    def __init__(self, embed, answer):
        self.embed, self.answer = embed, answer
        super().__init__(("127.0.0.1", 0), _Handler)

    def handle_error(self, request, client_address):
        # A disconnected client must not cause a traceback containing request data.
        pass


def _stop(process):
    if process.poll() is None:
        process.terminate()
        try:
            process.wait(timeout=5)
        except subprocess.TimeoutExpired:
            process.kill()
            process.wait(timeout=5)
    process.stdout.close()


def local_models(cleanup: ExitStack, model_root: Path) -> dict[str, str]:
    """Start both local fixtures and keep them alive until cleanup exits."""
    bge, qwen = (_weights(model_root, model) for model in (BGE, QWEN))
    env = {key: os.environ[key] for key in ("PATH", "SYSTEMROOT", "WINDIR", "TEMP", "TMP", "HOME",
                                          "USERPROFILE", "LOCALAPPDATA", "APPDATA") if key in os.environ}
    env.update(HF_HUB_OFFLINE="1", TRANSFORMERS_OFFLINE="1", HF_HUB_DISABLE_TELEMETRY="1",
               HF_HUB_DISABLE_IMPLICIT_TOKEN="1", TOKENIZERS_PARALLELISM="false",
               OMP_NUM_THREADS="2", MKL_NUM_THREADS="2", CUDA_VISIBLE_DEVICES="")
    process = subprocess.Popen(
        [sys.executable, "-I", "-B", str(Path(__file__).resolve()), str(bge), str(qwen)],
        env=env, stdin=subprocess.DEVNULL, stdout=subprocess.PIPE, stderr=subprocess.DEVNULL,
        creationflags=getattr(subprocess, "CREATE_NO_WINDOW", 0))
    # Only a numeric readiness line crosses the pipe. Bound model startup even
    # on Windows, where select() cannot wait on subprocess pipes.
    try:
        ready = []
        reader = threading.Thread(target=lambda: ready.append(process.stdout.readline(16)), daemon=True)
        reader.start()
        reader.join(START_TIMEOUT)
        if reader.is_alive():
            raise RuntimeError("offline model startup timed out")
        port = ready[0].strip() if ready else b""
        if not port.isdigit() or not 0 < int(port) <= 65535 or process.poll() is not None:
            raise RuntimeError("offline model startup failed; check local weights, torch and transformers")
        url = f"http://127.0.0.1:{int(port)}/v1"
        cleanup.callback(_stop, process)
    except BaseException:
        _stop(process)
        raise
    return {"ONTOLOGY_TEST_EMBEDDING_URL": url, "ONTOLOGY_TEST_EMBEDDING_MODEL": BGE,
            "ONTOLOGY_TEST_KNOWLEDGE_URL": url, "ONTOLOGY_TEST_KNOWLEDGE_MODEL": QWEN}


if __name__ == "__main__":
    with _Server(*_load(Path(sys.argv[1]), Path(sys.argv[2]))) as server:
        print(server.server_address[1], flush=True)
        server.serve_forever()
