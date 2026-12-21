"""Protocol and lifecycle tests without model weights, torch or Docker."""
from contextlib import ExitStack, redirect_stderr, redirect_stdout
from http.client import HTTPConnection
import io
import json
from pathlib import Path
import socket
import subprocess
import sys
import threading
import unittest
from unittest.mock import Mock, patch

if __package__:
    from . import data_test_models as models
else:
    import data_test_models as models


class ModelHTTPTests(unittest.TestCase):
    def setUp(self):
        self.embed = Mock(return_value=[[0.6, 0.8], [1.0, 0.0]])
        self.answer = Mock(return_value=("synthetic", "stop"))
        self.server = models._Server(self.embed, self.answer)
        self.assertEqual(self.server.server_address[0], "127.0.0.1")
        self.assertGreater(self.server.server_address[1], 0)
        worker = threading.Thread(target=self.server.serve_forever, args=(0.01,), daemon=True)
        worker.start()
        self.addCleanup(self.server.server_close)
        self.addCleanup(worker.join, 2)
        self.addCleanup(self.server.shutdown)

    def post(self, path, body, status=200, headers=None):
        if not isinstance(body, bytes):
            body = json.dumps(body).encode()
        with ExitStack() as cleanup:
            client = HTTPConnection(*self.server.server_address, timeout=2)
            cleanup.callback(client.close)
            client.request("POST", path, body, headers or {})
            response = client.getresponse()
            self.assertEqual(response.status, status)
            payload = response.read()
            if status == 200:
                return json.loads(payload)
            self.assertEqual(payload, b"")

    def test_embeddings_preserve_index_order(self):
        texts = ["合成甲", "合成乙"]
        result = self.post("/v1/embeddings", {"model": models.BGE, "input": texts, "encoding_format": "float"})
        self.embed.assert_called_once_with(texts)
        self.assertEqual(result["data"], [{"index": 0, "embedding": [0.6, 0.8]},
                                          {"index": 1, "embedding": [1.0, 0.0]}])

    def test_chat_caps_output_and_preserves_finish_reason(self):
        messages = [{"role": "user", "content": "合成问题"}]
        for requested, limit, reason in [(1200, 256, "stop"), (12, 12, "length")]:
            self.answer.return_value = ("synthetic", reason)
            result = self.post("/v1/chat/completions", {
                "model": models.QWEN, "messages": messages, "max_tokens": requested, "stream": False})
            self.answer.assert_called_with(messages, limit)
            self.assertEqual(result["choices"], [
                {"finish_reason": reason, "message": {"role": "assistant", "content": "synthetic"}}])

    def test_unknown_path_consumes_only_a_bounded_body_before_reply(self):
        from email.message import Message
        for size, consumed in ((8, 8), (models.MAX_BODY + 1, 0)):
            handler = object.__new__(models._Handler)
            handler.path = "/other"
            handler.headers = Message()
            handler.headers["Content-Length"] = str(size)
            handler.rfile = io.BytesIO(b"not json" + b"extra")
            handler.send_error = Mock()
            handler.infer = Mock()
            handler.do_POST()
            handler.send_error.assert_called_once_with(404)
            self.assertEqual(handler.rfile.tell(), consumed)
            handler.infer.assert_not_called()

    def test_invalid_requests_never_reach_inference(self):
        path = "/v1/embeddings"
        self.post("/other", {}, 404)
        self.post(path, b"", 413, {"Content-Length": str(models.MAX_BODY + 1)})
        self.post(path, b"", 400, {"Transfer-Encoding": "chunked"})
        self.post(path, b"{", 422)
        self.post(path, {"model": "other", "input": ["x"]}, 422)
        for texts in ([], ["x"] * 33, ["x" * 2049], [None], "x"):
            self.post(path, {"model": models.BGE, "input": texts}, 422)
        chat = {"model": models.QWEN, "messages": [{"role": "user", "content": "x"}]}
        for bad in ({"max_tokens": True}, {"max_tokens": 0}, {"stream": True}, {"messages": [{}]}):
            self.post("/v1/chat/completions", {**chat, **bad}, 422)
        self.embed.assert_not_called()
        self.answer.assert_not_called()

    def test_errors_are_empty_and_silent(self):
        self.embed.side_effect = RuntimeError("private synthetic content")
        with redirect_stdout(io.StringIO()) as out, redirect_stderr(io.StringIO()) as err:
            self.post("/v1/embeddings", {"model": models.BGE, "input": ["private synthetic content"]}, 500)
        self.assertEqual(out.getvalue() + err.getvalue(), "")

    def test_partial_request_times_out(self):
        with patch.object(models._Handler, "timeout", 0.1):
            with socket.create_connection(self.server.server_address, timeout=2) as client:
                client.sendall(b"POST /v1/embeddings HTTP/1.0\r\nContent-Length: 10\r\n\r\n{")
                self.assertIn(b" 408 ", client.recv(128))
        self.embed.assert_not_called()


class ModelLifecycleTests(unittest.TestCase):
    def test_loaders_require_local_safetensors_without_remote_code(self):
        torch, transformers = Mock(), Mock()
        torch.inference_mode.return_value = lambda fn: fn
        with patch.dict(sys.modules, {"torch": torch, "transformers": transformers}):
            models._load(Path("bge"), Path("qwen"))
        torch.set_num_threads.assert_called_once_with(2)
        options = {"local_files_only": True, "trust_remote_code": False}
        tokenizer = transformers.AutoTokenizer.from_pretrained
        self.assertEqual(tokenizer.call_count, 2)
        tokenizer.assert_any_call("bge", **options)
        tokenizer.assert_any_call("qwen", **options)
        transformers.AutoModel.from_pretrained.assert_called_once_with(
            "bge", use_safetensors=True, **options)
        transformers.AutoModelForCausalLM.from_pretrained.assert_called_once_with(
            "qwen", dtype=torch.float32, use_safetensors=True, **options)

    def test_missing_safetensors_rejected_before_startup(self):
        with patch.object(Path, "is_file", lambda p: p.suffix != ".safetensors"), \
                patch.object(subprocess, "Popen") as spawn, ExitStack() as cleanup:
            with self.assertRaisesRegex(RuntimeError, "incomplete offline fixture"):
                models.local_models(cleanup, Path("unused"))
            spawn.assert_not_called()

    def test_environment_and_cleanup(self):
        child = Mock(stdout=io.BytesIO(b"34567\n"))
        child.poll.return_value = None
        with patch.object(models, "_weights", return_value=Path("unused")), \
                patch.object(subprocess, "Popen", return_value=child) as spawn, ExitStack() as cleanup:
            result = models.local_models(cleanup, Path("unused"))
            self.assertEqual(result, {
                "ONTOLOGY_TEST_EMBEDDING_URL": "http://127.0.0.1:34567/v1",
                "ONTOLOGY_TEST_EMBEDDING_MODEL": "BAAI/bge-small-zh-v1.5",
                "ONTOLOGY_TEST_KNOWLEDGE_URL": "http://127.0.0.1:34567/v1",
                "ONTOLOGY_TEST_KNOWLEDGE_MODEL": "Qwen/Qwen2.5-0.5B-Instruct",
            })
            env = spawn.call_args.kwargs["env"]
            self.assertEqual(env["HF_HUB_OFFLINE"], "1")
            self.assertEqual(env["TRANSFORMERS_OFFLINE"], "1")
            self.assertNotIn("HF_TOKEN", env)
            child.terminate.assert_not_called()
        child.terminate.assert_called_once()
        child.wait.assert_called_once()
        self.assertTrue(child.stdout.closed)

    def test_bad_readiness_is_not_an_external_endpoint(self):
        child = Mock(stdout=io.BytesIO(b"0.0.0.0:1234\n"))
        child.poll.return_value = None
        with patch.object(models, "_weights", return_value=Path("unused")), \
                patch.object(subprocess, "Popen", return_value=child), ExitStack() as cleanup:
            with self.assertRaisesRegex(RuntimeError, "startup failed"):
                models.local_models(cleanup, Path("unused"))
            child.terminate.assert_called_once()
            self.assertTrue(child.stdout.closed)

    def test_startup_timeout_reaps_child_immediately(self):
        child = Mock()
        child.poll.return_value = None
        child.wait.side_effect = [subprocess.TimeoutExpired("child", 5), 0]
        with patch.object(models, "_weights", return_value=Path("unused")), \
                patch.object(subprocess, "Popen", return_value=child), \
                patch.object(threading, "Thread") as thread, ExitStack() as cleanup:
            thread.return_value.is_alive.return_value = True
            with self.assertRaisesRegex(RuntimeError, "startup timed out"):
                models.local_models(cleanup, Path("unused"))
            child.terminate.assert_called_once()
            child.kill.assert_called_once()
            child.stdout.close.assert_called_once()


if __name__ == "__main__":
    unittest.main()
