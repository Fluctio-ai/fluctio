#!/usr/bin/env python3
"""Extract a unified model metadata table from docs/models.json (or models.dev).

Default (offline, unchanged):
    python scripts/extract_model_meta.py
    Input : docs/models.json  ({"models": [{id, contextWindow, maxOutputTokens, ...}]})
    Output: internal/config/model_meta.json

Refresh from models.dev (used by local maintenance and the Docker build):
    python scripts/extract_model_meta.py --refresh [--url https://models.dev/api.json]
    python scripts/extract_model_meta.py --refresh --from-file api.json

Each entry carries ``contextWindow`` (input token limit), ``maxOutputTokens``
(output token limit), and input/output modalities. Duplicate model IDs across
providers resolve by (rank, provider-key) so canonical first-party entries win:
  rank 0 = canonical_model_id belongs to this provider
  rank 1 = bare/native self-reference (no canonical prefix pointing elsewhere)
  rank 2 = aggregator / third-party relay
On any fetch/parse failure in --refresh mode nothing is overwritten and the
exit code is non-zero, so callers (e.g. Dockerfile) can fall back to the
committed internal/config/model_meta.json.
"""

from __future__ import annotations

import argparse
import datetime as dt
import json
import os
import sys
import tempfile
import urllib.request
from pathlib import Path

DEFAULT_URL = "https://models.dev/api.json"


def _as_int(val) -> int | None:
    """Coerce val to int when it is a real integer (bool rejected)."""
    if isinstance(val, bool):
        return None
    if isinstance(val, int):
        return val
    if isinstance(val, float) and val.is_integer():
        return int(val)
    return None


def extract(models: list) -> dict[str, dict]:
    out: dict[str, dict] = {}
    for m in models:
        if not isinstance(m, dict):
            continue
        mid = m.get("id")
        cw = _as_int(m.get("contextWindow"))
        # Skip aggregator-prefixed ids ("anthropic/claude-opus-4-8"): the
        # bare id already substring-matches prefixed model strings, and a
        # longer prefixed key would out-match a user's local override for
        # the bare id (documented to wholly replace builtin).
        if not mid or "/" in mid or cw is None or cw <= 0:
            continue  # need a bare id + a usable contextWindow
        mt = _as_int(m.get("maxOutputTokens"))
        entry: dict[str, object] = {
            "contextWindow": cw,
            "maxTokens": mt if (mt is not None and mt > 0) else 0,
        }
        # Modalities project verbatim so callers can route by capability
        # (ModelMeta.SupportsVision reads inputModalities).
        for f in ("inputModalities", "outputModalities"):
            v = m.get(f)
            if isinstance(v, list) and v:
                entry[f] = v
        out[mid] = entry
    return out


def _canonical_rank(provider_key: str, model_id: str, canonical) -> int:
    """Rank a provider's copy of a model (lower wins; ties break by key)."""
    if isinstance(canonical, str) and canonical:
        owner, sep, _ = canonical.partition("/")
        if sep and owner == provider_key:
            return 0
        if not sep and canonical == model_id:
            return 1
        return 2
    # No canonical pointer: bare ids declared on a provider are first-party;
    # "vendor/model" ids without a canonical pointer belong to that vendor.
    return 1 if "/" not in model_id else 2


def normalize_snapshot(raw: dict, label: str) -> dict:
    """Project models.dev's /api.json provider map into docs/models.json form."""
    if not isinstance(raw, dict) or not raw:
        raise ValueError("models.dev payload is not a non-empty provider map")
    best: dict[str, tuple[int, str, dict]] = {}
    for provider_key, provider in raw.items():
        if not isinstance(provider, dict):
            continue
        models = provider.get("models")
        if not isinstance(models, dict):
            continue
        for mid, m in models.items():
            if not isinstance(mid, str) or not isinstance(m, dict):
                continue
            lim = m.get("limit") if isinstance(m.get("limit"), dict) else {}
            cw = _as_int(lim.get("context"))
            if cw is None or cw <= 0:
                continue
            entry: dict[str, object] = {
                "id": mid,
                "contextWindow": cw,
                "maxOutputTokens": _as_int(lim.get("output")) or 0,
                "ownedBy": provider_key,
            }
            if isinstance(m.get("name"), str):
                entry["name"] = m["name"]
            mods = m.get("modalities") if isinstance(m.get("modalities"), dict) else {}
            for src_k, dst_k in (("input", "inputModalities"), ("output", "outputModalities")):
                v = mods.get(src_k)
                if isinstance(v, list) and v:
                    entry[dst_k] = v
            rank = _canonical_rank(provider_key, mid, m.get("canonical_model_id"))
            prev = best.get(mid)
            if prev is None or (rank, provider_key) < (prev[0], prev[1]):
                best[mid] = (rank, provider_key, entry)
    if not best:
        raise ValueError("models.dev payload yielded zero usable models")
    ordered = [best[k][2] for k in sorted(best)]
    return {"version": label, "models": ordered}


def fetch_snapshot(url: str, timeout: float) -> dict:
    req = urllib.request.Request(url, headers={"User-Agent": "fluctio-model-meta-refresh/1.0"})
    with urllib.request.urlopen(req, timeout=timeout) as resp:
        if resp.status != 200:
            raise ValueError(f"GET {url}: HTTP {resp.status}")
        return json.loads(resp.read().decode("utf-8"))


def _write_json_atomic(path: Path, payload: dict) -> None:
    path.parent.mkdir(parents=True, exist_ok=True)
    fd, tmp = tempfile.mkstemp(dir=str(path.parent), prefix=path.name + ".", suffix=".tmp")
    try:
        with os.fdopen(fd, "w", encoding="utf-8") as fh:
            json.dump(payload, fh, ensure_ascii=False, indent=2, sort_keys=True)
            fh.write("\n")
        os.replace(tmp, path)
    except BaseException:
        if os.path.exists(tmp):
            os.unlink(tmp)
        raise


def main() -> int:
    parser = argparse.ArgumentParser(description=__doc__.splitlines()[0])
    parser.add_argument("--refresh", action="store_true", help="refresh docs/models.json from models.dev first")
    parser.add_argument("--from-file", type=Path, help="read a saved models.dev api.json instead of HTTP")
    parser.add_argument("--url", default=os.environ.get("MODELS_DEV_URL", DEFAULT_URL))
    parser.add_argument("--timeout", type=float, default=30.0)
    args = parser.parse_args()

    repo = Path(__file__).resolve().parent.parent
    src = repo / "docs" / "models.json"
    dst = repo / "internal" / "config" / "model_meta.json"

    try:
        if args.refresh or args.from_file:
            if args.from_file:
                raw = json.loads(args.from_file.read_text(encoding="utf-8"))
            else:
                raw = fetch_snapshot(args.url, args.timeout)
            today = dt.datetime.now(dt.timezone.utc).strftime("%Y-%m-%d")
            snapshot = normalize_snapshot(raw, f"{today} models.dev snapshot (canonical-provider entries win)")
            # Only persist after the full payload validated and normalized.
            _write_json_atomic(src, snapshot)
            models = snapshot["models"]
        else:
            with src.open("r", encoding="utf-8") as fh:
                data = json.load(fh)
            models = data.get("models", []) if isinstance(data, dict) else []

        out = extract(models)
        if not out:
            raise ValueError("extracted model table is empty")
        _write_json_atomic(dst, out)
    except Exception as exc:
        print(f"extract_model_meta: {exc}", file=sys.stderr)
        return 1

    print(f"wrote {len(out)} models -> {dst.relative_to(repo)}")
    return 0


if __name__ == "__main__":
    sys.exit(main())
