#!/usr/bin/env python3
"""Deterministic token-hash stub embedder (OpenAI-compatible /embeddings).

CI has no GPU/LM Studio, so the eval gate measures PIPELINE correctness
(ingest -> embed -> retrieve -> hybrid fuse), not embedding quality. This
stub maps each lowercase alphanumeric token into dimension buckets with a
sign, sums per text, and L2-normalizes: texts sharing tokens get high
cosine similarity, deterministically, with zero network access.

Endpoints:
  POST /embeddings      {"model","input": str|list[str], "dimensions"?: int}
  POST /v1/embeddings   same (some clients prefix /v1)
  GET  /health          {"status":"ok"}

Env:
  STUB_PORT   listen port (default 8080)
  STUB_DIM    default dimensions when the request omits them (default 64)
"""

import hashlib
import json
import math
import os
import re
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer

TOKEN_RE = re.compile(r"[a-z0-9]+")
DEFAULT_DIM = int(os.environ.get("STUB_DIM", "64"))


def embed_text(text: str, dim: int) -> list:
    vec = [0.0] * dim
    for tok in TOKEN_RE.findall(text.lower()):
        h = hashlib.sha256(tok.encode()).digest()
        idx = int.from_bytes(h[:4], "big") % dim
        sign = 1.0 if (h[4] & 1) else -1.0
        # Weight by a stable per-token magnitude so frequent short tokens
        # do not dominate: 1 + (second hash byte mod 8) / 8.
        vec[idx] += sign * (1.0 + (h[5] % 8) / 8.0)
    norm = math.sqrt(sum(v * v for v in vec))
    if norm > 0:
        vec = [v / norm for v in vec]
    return vec


class Handler(BaseHTTPRequestHandler):
    server_version = "stub-embed/1.0"

    def log_message(self, format, *args):  # quiet; CI logs stay readable
        pass

    def _send(self, code: int, obj: dict):
        body = json.dumps(obj).encode()
        self.send_response(code)
        self.send_header("Content-Type", "application/json")
        self.send_header("Content-Length", str(len(body)))
        self.end_headers()
        self.wfile.write(body)

    def do_GET(self):
        if self.path.rstrip("/") in ("", "/health", "/v1/health"):
            self._send(200, {"status": "ok"})
        else:
            self._send(404, {"error": "not found"})

    def do_POST(self):
        if self.path.rstrip("/") not in ("", "/embeddings", "/v1/embeddings"):
            self._send(404, {"error": "not found"})
            return
        try:
            length = int(self.headers.get("Content-Length", "0") or 0)
        except ValueError:
            length = 0
        try:
            payload = json.loads(self.rfile.read(length) or b"{}")
        except (ValueError, OSError):
            self._send(400, {"error": "invalid JSON"})
            return
        raw = payload.get("input", "")
        texts = raw if isinstance(raw, list) else [raw]
        try:
            dim = int(payload.get("dimensions") or DEFAULT_DIM)
        except (TypeError, ValueError):
            dim = DEFAULT_DIM
        dim = max(8, min(dim, 4096))
        data = [
            {"object": "embedding", "index": i, "embedding": embed_text(str(t), dim)}
            for i, t in enumerate(texts)
        ]
        self._send(200, {"object": "list", "data": data, "model": payload.get("model", "stub-hash")})


if __name__ == "__main__":
    port = int(os.environ.get("STUB_PORT", "8080"))
    srv = ThreadingHTTPServer(("0.0.0.0", port), Handler)
    print(f"stub-embed on :{port} (default dim {DEFAULT_DIM})", flush=True)
    srv.serve_forever()
