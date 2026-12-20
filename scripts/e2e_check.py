"""Self-contained smoke test for a running mping service.

Usage: python scripts/e2e_check.py [base_url]
It reads today's playlist, downloads audio/cover, posts state and checks
admin protection. It leaves a like/play on the first track and regenerates
today's playlist, so point it at a test instance if that matters.
"""
import json
import sys
import time
import urllib.error
import urllib.request

BASE = sys.argv[1] if len(sys.argv) > 1 else "http://127.0.0.1:9876"
ADMIN = {"X-MPing-Admin": "1"}


def call(method, path, obj=None, headers=None):
    data = json.dumps(obj or {}).encode("utf-8") if obj is not None else None
    hdrs = dict(headers or {})
    if data:
        hdrs["Content-Type"] = "application/json"
    req = urllib.request.Request(BASE + path, data=data, headers=hdrs, method=method)
    try:
        with urllib.request.urlopen(req) as r:
            return r.status, json.load(r)
    except urllib.error.HTTPError as e:
        return e.code, json.load(e)


def raw(path, headers=None):
    req = urllib.request.Request(BASE + path, headers=headers or {})
    try:
        with urllib.request.urlopen(req) as r:
            return r.status, r.read(), r.headers
    except urllib.error.HTTPError as e:
        return e.code, e.read(), e.headers


status, health = call("GET", "/health")
print("health:", status, health)
assert status == 200 and health["ok"]

status, _ = call("GET", "/admin/state")
print("admin without local header rejected:", status)
assert status == 403

status, today = call("GET", "/api/today")
if not today.get("tracks"):
    status, _ = call("POST", "/admin/regenerate", {}, ADMIN)
    assert status == 200
    status, today = call("GET", "/api/today")
tracks = today["tracks"]
print("playlist:", today["date"], "tracks", len(tracks))
assert len(tracks) > 0
assert not today.get("preparing"), "a generated playlist must not be marked preparing"
ids = {t["id"] for t in tracks}

t0 = tracks[0]
status, audio, headers = raw(t0["audio_url"])
print("audio:", status, len(audio), "bytes", headers.get("Content-Type"))
assert status == 200 and len(audio) > 1000

etag = headers.get("ETag")
assert etag, "audio response has no ETag"
assert "no-cache" in headers.get("Cache-Control", ""), "audio must be revalidated against ETag"
status, _, _ = raw(t0["audio_url"], {"If-None-Match": etag})
print("conditional audio:", status)
assert status == 304
status, part, _ = raw(t0["audio_url"], {"Range": "bytes=0-99"})
print("range audio:", status, len(part))
assert status == 206 and len(part) == 100

status, cover, headers = raw(t0["cover_url"])
print("cover:", status, len(cover), "bytes", headers.get("Content-Type"))
assert status == 200 and len(cover) > 100
assert "no-cache" in headers.get("Cache-Control", ""), "cover must be revalidated against ETag"

now_ms = int(time.time() * 1000)
status, _ = call("POST", "/api/state", {"track_id": t0["id"], "preference": "like", "preference_at": now_ms})
assert status == 200
status, _ = call("POST", "/api/state", {"track_id": t0["id"], "played_at": now_ms})
assert status == 200
status, _ = call("POST", "/api/state", {"track_id": t0["id"], "played_at": now_ms})
assert status == 200
# An older offline dislike must not override the newer like.
status, _ = call("POST", "/api/state", {"track_id": t0["id"], "preference": "dislike", "preference_at": now_ms - 1000})
assert status == 200

status, state = call("GET", "/admin/state", headers=ADMIN)
print("counts:", state["counts"])
assert status == 200
assert state["counts"]["likes"] >= 1
assert state["counts"]["plays"] >= 1

status, _ = call("POST", "/api/state", {"track_id": "nope", "preference": "like"})
print("unknown track rejected:", status)
assert status == 404
status, _ = call("POST", "/api/state", {"track_id": t0["id"], "preference": "love"})
assert status == 400

status, _ = call("POST", "/admin/regenerate", {}, ADMIN)
assert status == 200
status, today2 = call("GET", "/api/today")
new_ids = {t["id"] for t in today2["tracks"]}
print("regenerated:", len(new_ids), "tracks, overlap:", len(ids & new_ids))
assert not (ids & new_ids), "regenerate repeated today's tracks"

print("ALL CHECKS PASSED")
