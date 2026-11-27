import argparse
import json
import os
import re
import subprocess
import sys
import time
from datetime import datetime
from pathlib import Path

VALID_KEY = re.compile(r"^[A-Za-z0-9_-]+$")
DEFAULT_EXTS = {".mp4", ".mkv", ".mov", ".webm", ".mp3", ".m4a", ".flac", ".opus", ".ogg"}


def load_index(path: Path) -> dict[str, dict[str, int]]:
    if not path.exists():
        return {}
    with path.open("r", encoding="utf-8-sig") as f:
        return json.load(f)


def save_index(path: Path, data: dict[str, dict[str, int]]) -> None:
    tmp = path.with_suffix(path.suffix + ".tmp")
    with tmp.open("w", encoding="utf-8") as f:
        json.dump(data, f, ensure_ascii=False, indent=2)
        f.write("\n")
    os.replace(tmp, path)


def upload_file(
    api_base: str,
    bot_token: str,
    chat_id: str,
    file_path: Path,
    upload_filename: str | None = None,
    timeout_sec: int = 600,
) -> dict:
    url = f"{api_base}/bot{bot_token}/sendDocument"
    doc_field = f"document=@{file_path}"
    if upload_filename:
        doc_field += f";filename={upload_filename}"
    cmd = [
        "curl.exe",
        "-sS",
        "--max-time",
        str(timeout_sec),
        "-X",
        "POST",
        url,
        "-F",
        f"chat_id={chat_id}",
        "-F",
        doc_field,
    ]
    res = subprocess.run(cmd, capture_output=True, text=True, encoding="utf-8")
    if res.returncode != 0:
        raise RuntimeError(f"curl failed ({res.returncode}): {res.stderr.strip()}")
    try:
        return json.loads(res.stdout)
    except json.JSONDecodeError as exc:
        raise RuntimeError(f"invalid JSON response: {res.stdout[:300]!r}") from exc


def parse_args() -> argparse.Namespace:
    parser = argparse.ArgumentParser(
        description="Batch upload media files to a Telegram group via local Bot API and update video-index.json."
    )
    parser.add_argument("--dir", dest="video_dir", default=os.environ.get("UPLOAD_DIR", ""), help="Directory containing files to upload")
    parser.add_argument("--chat-id", default=os.environ.get("UPLOAD_CHAT_ID", ""), help="Target Telegram group/channel chat_id (e.g. -100...)")
    parser.add_argument("--suffix", default=os.environ.get("UPLOAD_KEY_SUFFIX", ""), help="Suffix appended to file stem for index key (e.g. -opus)")
    parser.add_argument("--rename-with-suffix", action="store_true", help="Also append suffix to the uploaded filename sent to Telegram")
    parser.add_argument("--index", default=os.environ.get("VIDEO_INDEX_FILE", "video-index.json"), help="Path to video-index.json")
    parser.add_argument("--api-base", default=os.environ.get("BOT_API_BASE", "http://127.0.0.1:8081"), help="Local Bot API base URL")
    parser.add_argument("--interval", type=float, default=float(os.environ.get("UPLOAD_INTERVAL_SEC", "3.05")), help="Minimum seconds between uploads (default 3.05s for ~20/min group rate limit)")
    parser.add_argument("--limit", type=int, default=0, help="Stop after uploading this many new files (0 = no limit)")
    parser.add_argument("--max-retries", type=int, default=5, help="Max retries on transient network errors")
    return parser.parse_args()


def log(msg: str) -> None:
    ts = datetime.now().strftime("%Y-%m-%d %H:%M:%S")
    print(f"[{ts}] {msg}", flush=True)


def main() -> None:
    args = parse_args()
    bot_token = os.environ.get("UPLOAD_BOT_TOKEN", "").strip()
    if not bot_token:
        log("ERROR: UPLOAD_BOT_TOKEN environment variable is required.")
        sys.exit(1)
    if not args.video_dir or not args.chat_id:
        log("ERROR: --dir and --chat-id are required.")
        sys.exit(1)

    api_base = args.api_base.rstrip("/")
    video_dir = Path(args.video_dir)
    index_path = Path(args.index)

    index = load_index(index_path)
    existing_keys = {k: gid for gid, group in index.items() for k in group}
    index.setdefault(args.chat_id, {})

    files = sorted(
        p for p in video_dir.iterdir()
        if p.is_file() and p.suffix.lower() in DEFAULT_EXTS
    )
    total = len(files)
    log(f"Found {total} files in {video_dir} | target chat={args.chat_id} | suffix={args.suffix!r}")

    uploaded = 0
    skipped = 0
    started_at = time.monotonic()

    for i, file_path in enumerate(files, 1):
        key = f"{file_path.stem}{args.suffix}"
        if not VALID_KEY.match(key):
            log(f"[{i}/{total}] SKIP invalid key: {key!r} (file: {file_path.name})")
            skipped += 1
            continue
        if key in existing_keys:
            skipped += 1
            if skipped <= 5 or skipped % 200 == 0:
                log(f"[{i}/{total}] SKIP exists ({existing_keys[key]}): {key}")
            continue

        upload_name = f"{key}{file_path.suffix}" if args.rename_with_suffix else file_path.name
        transient_errors = 0

        while True:
            t0 = time.monotonic()
            try:
                resp = upload_file(api_base, bot_token, args.chat_id, file_path, upload_filename=upload_name)
                transient_errors = 0
            except Exception as exc:
                transient_errors += 1
                if transient_errors > args.max_retries:
                    log(f"[{i}/{total}] ERROR {file_path.name} after {args.max_retries} retries: {exc}")
                    sys.exit(1)
                backoff = min(5 * transient_errors, 30)
                log(f"[{i}/{total}] WARN {file_path.name}: {exc} -> retry {transient_errors}/{args.max_retries} in {backoff}s")
                time.sleep(backoff)
                continue

            if resp.get("ok"):
                result = resp["result"]
                msg_id = int(result["message_id"])
                actual_chat = str(result["chat"]["id"])
                doc_name = (result.get("document") or {}).get("file_name", "")
                index.setdefault(actual_chat, {})[key] = msg_id
                existing_keys[key] = actual_chat
                save_index(index_path, index)
                uploaded += 1
                elapsed = time.monotonic() - t0
                if uploaded <= 5 or uploaded % 25 == 0 or args.limit:
                    rate = uploaded / max(time.monotonic() - started_at, 0.001) * 60
                    remaining = total - i
                    eta_min = remaining / max(rate, 0.01)
                    log(
                        f"[{i}/{total}] OK {key} -> chat {actual_chat}, msg {msg_id} "
                        f"(name={doc_name!r}, {elapsed:.1f}s | done={uploaded}, rate={rate:.1f}/min, ETA~{eta_min:.0f}m)"
                    )
                if args.limit and uploaded >= args.limit:
                    log(f"Reached --limit {args.limit}. Stopping.")
                    return
                wait_left = args.interval - elapsed
                if wait_left > 0:
                    time.sleep(wait_left)
                break

            if resp.get("error_code") == 429:
                wait = int(resp.get("parameters", {}).get("retry_after", 5)) + 1
                log(f"[{i}/{total}] Rate limited (429), sleeping {wait}s...")
                time.sleep(wait)
                continue

            log(f"[{i}/{total}] FAILED {file_path.name}: {resp}")
            sys.exit(1)

    log(f"Done. Uploaded {uploaded} new files, skipped {skipped}.")


if __name__ == "__main__":
    main()
