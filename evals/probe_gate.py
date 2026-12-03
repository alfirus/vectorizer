#!/usr/bin/env python3
"""Eval-gate feature probes (10 checks against a live vectorizer).

Covers the product paths the recall harness does NOT assert structurally:
hybrid fusion, section-splice updates, full-content replace, fleet-wide
search, SEARCH_EXCLUDE_WORKSPACES filtering, grep, and CRUD round-trips.

Usage: BASE=http://localhost:8091 python3 evals/probe_gate.py
Exit 0 when 10/10 pass, 1 otherwise. VECTORIZER_API_KEY is attached when set
(CI runs loopback-open, so it is usually unset).
"""

import json
import os
import sys
import time
import urllib.error
import urllib.parse
import urllib.request

BASE = os.environ.get("BASE", "http://localhost:8091").rstrip("/")
API_KEY = os.environ.get("VECTORIZER_API_KEY", "")
RUN = str(int(time.time()))
# Underscores, not dashes: collection names canonicalize dashes away while
# chunk metadata keeps the raw id, so a dashed name is invisible to the
# /search/all fan-out (which derives ids from collection names). Product bug
# filed as follow-up; the gate uses canonical-safe names (t_5b2fbe4c).
WS = "eval_probe_%s" % RUN
FIN_WS = "finance"
MARKER = "probegate-marker-%s" % RUN

results = []


def req(method, path, body=None, retries=4):
    data = json.dumps(body).encode() if body is not None else None
    for attempt in range(retries + 1):
        r = urllib.request.Request(BASE + path, data=data, method=method)
        if body is not None:
            r.add_header("Content-Type", "application/json")
        if API_KEY:
            r.add_header("X-API-Key", API_KEY)
        try:
            with urllib.request.urlopen(r, timeout=60) as resp:
                raw = resp.read().decode()
                try:
                    return resp.status, json.loads(raw)
                except ValueError:
                    return resp.status, {"_raw": raw}
        except urllib.error.HTTPError as e:
            if e.code == 429 and attempt < retries:
                time.sleep(2)  # server token bucket: back off, don't flake
                continue
            try:
                return e.code, json.loads(e.read().decode())
            except ValueError:
                return e.code, {}
        except Exception as e:  # connection refused etc.
            return -1, {"_error": str(e)}
    return 429, {"_error": "rate limited, retries exhausted"}


def check(name, ok, detail=""):
    results.append((name, bool(ok)))
    print("%s %s %s" % ("PASS" if ok else "FAIL", name, detail), flush=True)


def msg_id(resp) -> str:
    """Ingest id, accepting both the flat {"id"} shape and legacy {"results":[{"id"}]}."""
    if isinstance(resp, dict):
        if isinstance(resp.get("id"), str) and resp["id"]:
            return resp["id"]
        try:
            return (resp.get("results") or [{}])[0].get("id", "")
        except (AttributeError, IndexError, TypeError):
            return ""
    return ""


def search_docs(payload):
    status, out = req("POST", "/api/v1/messages/search", payload)
    if status != 200:
        return []
    return [d.get("document", "") for d in out.get("results", [])]


def main():
    # 1. health: server up, chroma reachable, embedder healthy (stub in CI)
    status, h = req("GET", "/api/v1/health")
    check("health", status == 200 and h.get("chromadb") == "ok"
          and h.get("embedding") == "ok",
          "status=%s chroma=%s embed=%s" % (status, h.get("chromadb"), h.get("embedding")))

    # 2. ingest round-trip: 201 + stable id
    status, ing = req("POST", "/api/v1/messages", {
        "workspace_id": WS, "session_id": "s1", "role": "user",
        "content": "Probe %s record: the harbor lighthouse flashes teal every third tide." % MARKER})
    mid = msg_id(ing)
    check("ingest", status in (200, 201) and bool(mid), "status=%s id=%s" % (status, mid[:8]))
    time.sleep(1)  # let the hybrid index settle before the presence probes

    # 3. hybrid search (product default) finds the marker doc
    docs = search_docs({"query": "harbor lighthouse teal %s" % MARKER,
                        "n_results": 50,
                        "where": {"workspace_id": WS, "hybrid": True}})
    check("hybrid_search", any(MARKER in d for d in docs), "hits=%d" % len(docs))

    # 4. fleet-wide search (/search/all, hybrid default ON) finds it too
    status, out = req("POST", "/api/v1/messages/search/all",
                      {"query": "harbor lighthouse teal %s" % MARKER, "n_results": 50})
    all_docs = [d.get("document", "") for d in (out.get("results") or [])] if status == 200 else []
    check("search_all", status == 200 and any(MARKER in d for d in all_docs),
          "status=%s hits=%d" % (status, len(all_docs)))

    # 5. section splice: named ## sections replace in place, id stable
    status, ing2 = req("POST", "/api/v1/messages", {
        "workspace_id": WS, "session_id": "s2", "role": "user",
        "content": "## Harbor\nold harbor note %s.\n\n## Beacon\nold beacon note." % MARKER})
    mid2 = msg_id(ing2)
    if mid2:
        time.sleep(1)  # settle before splice
    status, sp = req("PUT", "/api/v1/messages/%s" % mid2, {
        "workspace_id": WS, "sections": {"Beacon": "new beacon note %s" % MARKER}}) if mid2 else (-1, {})
    check("section_splice", status == 200 and sp.get("updated") is True,
          "status=%s updated=%s" % (status, sp.get("updated")))

    # 6. splice verify: GET by id reflects the new section text
    status, got = req("GET", "/api/v1/messages/%s?workspace_id=%s" % (mid2, WS)) if mid2 else (-1, {})
    blob = json.dumps(got)
    check("splice_verify", status == 200 and ("new beacon note %s" % MARKER) in blob,
          "status=%s" % status)

    # 7. full-content replace keeps the id and swaps the text
    status, rep = req("PUT", "/api/v1/messages/%s" % mid2, {
        "workspace_id": WS, "session_id": "s2", "role": "user",
        "content": "Replaced harbor record %s, no sections remain." % MARKER}) if mid2 else (-1, {})
    check("content_replace", status == 200 and rep.get("updated") is True and rep.get("id") == mid2,
          "status=%s" % status)

    # 8. SEARCH_EXCLUDE_WORKSPACES: finance visible scoped, hidden fleet-wide.
    # The fleet query shares the MARKER token with the probe-WS doc, so assert
    # on the finance doc's distinctive text (not the marker alone): with no
    # relevance floor in CI, low-similarity docs are returned, and only the
    # finance-sourced doc must be absent fleet-wide.
    fdoc = "finance ledger note %s, visible only to scoped reads." % MARKER
    req("POST", "/api/v1/messages", {
        "workspace_id": FIN_WS, "session_id": "s1", "role": "user", "content": fdoc})
    time.sleep(1)
    scoped = search_docs({"query": "finance ledger %s" % MARKER, "n_results": 50,
                          "where": {"workspace_id": FIN_WS, "hybrid": True}})
    status, fall = req("POST", "/api/v1/messages/search/all",
                       {"query": "finance ledger %s" % MARKER, "n_results": 50})
    fleet = [d.get("document", "") for d in (fall.get("results") or [])] if status == 200 else ["<http %s>" % status]
    check("exclude_workspaces", any(fdoc in d for d in scoped)
          and not any(fdoc in d for d in fleet),
          "scoped=%d fleet=%d" % (len(scoped), len(fleet)))

    # 9. delete: DELETE then GET is 404
    status, _ = req("DELETE", "/api/v1/messages/%s?workspace_id=%s" % (mid2, WS)) if mid2 else (-1, {})
    status2, _ = req("GET", "/api/v1/messages/%s?workspace_id=%s" % (mid2, WS)) if mid2 else (-1, {})
    check("delete", status == 200 and status2 == 404, "del=%s get=%s" % (status, status2))

    # 10. grep: exact-substring path finds the marker (dashboard relies on it)
    params = urllib.parse.urlencode({"workspace_id": WS, "q": MARKER})
    status, gout = req("GET", "/api/v1/messages/grep?%s" % params)
    gdocs = [d.get("document", "") for d in (gout.get("results") or [])] if status == 200 else []
    check("grep", status == 200 and any(MARKER in d for d in gdocs),
          "status=%s hits=%d" % (status, len(gdocs)))

    passed = sum(1 for _, ok in results if ok)
    print("probes %d/%d" % (passed, len(results)), flush=True)
    return 0 if passed == len(results) else 1


if __name__ == "__main__":
    sys.exit(main())
