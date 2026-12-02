import argparse
import json
import os
import re
import subprocess
import sys
import threading
import time
from concurrent.futures import FIRST_COMPLETED, ThreadPoolExecutor, wait
from datetime import datetime
from pathlib import Path

VALID_KEY = re.compile(r"^[A-Za-z0-9_-]+$")
DEFAULT_EXTS = {".mp4", ".mkv", ".mov", ".webm", ".mp3", ".m4a", ".flac", ".opus", ".ogg"}
# Telegram: at most 20 messages/min per group, i.e. one message every 3 seconds.
MIN_INTERVAL_SEC = 3.0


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
    parser.add_argument("--interval", type=float, default=float(os.environ.get("UPLOAD_INTERVAL_SEC", "3.05")), help="Minimum seconds between upload starts per group (floor 3s = 20/min; default 3.05s)")
    parser.add_argument("--concurrency", type=int, default=int(os.environ.get("UPLOAD_CONCURRENCY", "1")), help="Number of uploads in flight (start spacing still honours --interval)")
    parser.add_argument("--min-size-mb", type=float, default=float(os.environ.get("UPLOAD_MIN_SIZE_MB", "0")), help="Only upload files at least this size in MB (0 = no floor)")
    parser.add_argument("--max-size-mb", type=float, default=float(os.environ.get("UPLOAD_MAX_SIZE_MB", "0")), help="Only upload files at most this size in MB (0 = no ceiling)")
    parser.add_argument("--limit", type=int, default=0, help="Stop after uploading this many new files (0 = no limit)")
    parser.add_argument("--sort-by-size", action="store_true", help="Upload smallest files first instead of by name")
    parser.add_argument("--max-retries", type=int, default=8, help="Max retries on transient network errors")
    parser.add_argument("--retry-base-sec", type=float, default=30.0, help="Retry backoff step in seconds (attempt n waits n*step)")
    parser.add_argument("--retry-max-sec", type=float, default=180.0, help="Upper bound for a single retry backoff")
    parser.add_argument("--retry-failed-rounds", type=int, default=2, help="After the queue drains, retry failed files this many extra rounds (0 = off)")
    parser.add_argument("--failed-list", default="", help="Optional path to write the names still failing at the end")
    parser.add_argument("--timeout-sec", type=int, default=600, help="Per-upload curl timeout in seconds (raise it for big files on slow links)")
    return parser.parse_args()


def log(msg: str) -> None:
    ts = datetime.now().strftime("%Y-%m-%d %H:%M:%S")
    print(f"[{ts}] {msg}", flush=True)


class RateGate:
    """Space out upload start times so we stay under the per-chat message rate."""

    def __init__(self, interval_sec: float) -> None:
        self.interval = max(interval_sec, 0.0)
        self.next_at = 0.0
        self.lock = threading.Lock()

    def wait(self) -> None:
        if self.interval <= 0:
            return
        with self.lock:
            start_at = max(time.monotonic(), self.next_at)
            self.next_at = start_at + self.interval
        delay = start_at - time.monotonic()
        if delay > 0:
            time.sleep(delay)


class RateLimiter:
    """One RateGate per chat: at most one message per interval per group."""

    def __init__(self, interval_sec: float) -> None:
        self.interval = max(interval_sec, 0.0)
        self.gates: dict[str, RateGate] = {}
        self.lock = threading.Lock()

    def gate_for(self, chat_id: str) -> RateGate:
        with self.lock:
            gate = self.gates.get(chat_id)
            if gate is None:
                gate = RateGate(self.interval)
                self.gates[chat_id] = gate
            return gate


def rate_limit_wait(resp: dict) -> int | None:
    """Return seconds to wait if the response is a rate-limit error, else None."""
    if resp.get("error_code") == 429:
        return int(resp.get("parameters", {}).get("retry_after", 5))
    if resp.get("error_code") == 400:
        desc = str(resp.get("description", ""))
        if "too Many Requests" in desc:
            match = re.search(r"retry after (\d+)", desc)
            return int(match.group(1)) if match else 5
    return None


def upload_one(
    api_base: str,
    bot_token: str,
    chat_id: str,
    file_path: Path,
    key: str,
    limiter: RateLimiter,
    rename_with_suffix: bool,
    max_retries: int,
    timeout_sec: int = 600,
    retry_base_sec: float = 30.0,
    retry_max_sec: float = 180.0,
) -> tuple[dict, float]:
    upload_name = f"{key}{file_path.suffix}" if rename_with_suffix else file_path.name
    transient_errors = 0

    while True:
        limiter.gate_for(chat_id).wait()
        t0 = time.monotonic()
        try:
            resp = upload_file(api_base, bot_token, chat_id, file_path, upload_filename=upload_name, timeout_sec=timeout_sec)
        except Exception as exc:
            transient_errors += 1
            if transient_errors > max_retries:
                raise RuntimeError(f"failed after {max_retries} retries: {exc}") from exc
            backoff = min(retry_base_sec * transient_errors, retry_max_sec)
            log(f"WARN {file_path.name}: {exc} -> retry {transient_errors}/{max_retries} in {backoff:.0f}s")
            time.sleep(backoff)
            continue

        if resp.get("ok"):
            return resp, time.monotonic() - t0

        wait_sec = rate_limit_wait(resp)
        if wait_sec is not None:
            log(f"Rate limited on {file_path.name}, sleeping {wait_sec + 1}s...")
            time.sleep(wait_sec + 1)
            continue

        raise RuntimeError(f"rejected: {resp}")


def main() -> None:
    args = parse_args()
    bot_token = os.environ.get("UPLOAD_BOT_TOKEN", "").strip()
    if not bot_token:
        log("ERROR: UPLOAD_BOT_TOKEN environment variable is required.")
        sys.exit(1)
    if not args.video_dir or not args.chat_id:
        log("ERROR: --dir and --chat-id are required.")
        sys.exit(1)
    if args.concurrency < 1:
        log("ERROR: --concurrency must be >= 1.")
        sys.exit(1)

    # Telegram allows at most 20 messages/min per group, i.e. one every 3 seconds.
    if args.interval < MIN_INTERVAL_SEC:
        log(f"WARN --interval {args.interval:g}s is below the {MIN_INTERVAL_SEC:g}s per-group floor, using {MIN_INTERVAL_SEC:g}s.")
        args.interval = MIN_INTERVAL_SEC

    api_base = args.api_base.rstrip("/")
    video_dir = Path(args.video_dir)
    index_path = Path(args.index)

    index = load_index(index_path)
    existing_keys = {k: gid for gid, group in index.items() for k in group}
    index.setdefault(args.chat_id, {})

    files = [
        p for p in video_dir.iterdir()
        if p.is_file() and p.suffix.lower() in DEFAULT_EXTS
    ]
    if args.sort_by_size:
        files.sort(key=lambda p: (p.stat().st_size, p.name))
    else:
        files.sort()

    queue: list[tuple[Path, str]] = []
    skipped = 0
    filtered = 0
    min_bytes = args.min_size_mb * 1024 * 1024
    max_bytes = args.max_size_mb * 1024 * 1024
    for file_path in files:
        key = f"{file_path.stem}{args.suffix}"
        if not VALID_KEY.match(key):
            log(f"SKIP invalid key: {key!r} (file: {file_path.name})")
            skipped += 1
            continue
        if key in existing_keys:
            skipped += 1
            continue
        size = file_path.stat().st_size
        if size < min_bytes or (max_bytes and size > max_bytes):
            filtered += 1
            continue
        queue.append((file_path, key))

    total = len(queue)
    log(
        f"Found {len(files)} files in {video_dir} | target chat={args.chat_id} | suffix={args.suffix!r} "
        f"| already indexed/invalid={skipped} | outside size range={filtered} | to upload={total} | concurrency={args.concurrency}"
    )
    if not queue:
        log("Nothing to upload.")
        return

    limiter = RateLimiter(args.interval)
    uploaded = 0
    started_at = time.monotonic()
    failed: list[tuple[Path, str]] = []
    limit_reached = False
    pending: dict = {}

    def next_item():
        if not queue:
            return None
        return queue.pop(0)

    def submit_next(pool: ThreadPoolExecutor) -> bool:
        item = next_item()
        if item is None:
            return False
        file_path, key = item
        future = pool.submit(
            upload_one, api_base, bot_token, args.chat_id, file_path, key,
            limiter, args.rename_with_suffix, args.max_retries, args.timeout_sec,
            args.retry_base_sec, args.retry_max_sec,
        )
        pending[future] = (file_path, key)
        return True

    with ThreadPoolExecutor(max_workers=args.concurrency) as pool:
        for _ in range(args.concurrency):
            if not submit_next(pool):
                break

        while pending:
            done, _ = wait(list(pending), return_when=FIRST_COMPLETED)
            for future in done:
                file_path, key = pending.pop(future)
                try:
                    resp, elapsed = future.result()
                except Exception as exc:
                    failed.append((file_path, key))
                    log(f"ERROR {file_path.name}: {exc} (skipped; will retry after the queue drains)")
                    continue

                result = resp["result"]
                msg_id = int(result["message_id"])
                actual_chat = str(result["chat"]["id"])
                doc_name = (result.get("document") or {}).get("file_name", "")
                index.setdefault(actual_chat, {})[key] = msg_id
                existing_keys[key] = actual_chat
                uploaded += 1
                elapsed_total = time.monotonic() - started_at
                rate = uploaded / max(elapsed_total, 0.001) * 60
                eta_min = (total - uploaded) / max(rate, 0.01)
                log(
                    f"[{uploaded}/{total}] OK {key} -> chat {actual_chat}, msg {msg_id} "
                    f"(name={doc_name!r}, {elapsed:.1f}s | rate={rate:.1f}/min, ETA~{eta_min:.0f}m)"
                )
                if args.limit and uploaded >= args.limit:
                    limit_reached = True

            if limit_reached:
                log(f"Reached --limit {args.limit}. Draining in-flight uploads.")
                while pending:
                    done, _ = wait(list(pending), return_when=FIRST_COMPLETED)
                    for future in done:
                        file_path, key = pending.pop(future)
                        try:
                            resp, elapsed = future.result()
                        except Exception as exc:
                            failed.append((file_path, key))
                            log(f"ERROR {file_path.name}: {exc} (skipped; will retry after the queue drains)")
                            continue
                        result = resp["result"]
                        index.setdefault(str(result["chat"]["id"]), {})[key] = int(result["message_id"])
                        uploaded += 1
                break

            while len(pending) < args.concurrency:
                if not submit_next(pool):
                    break

    # Retry failed files in extra rounds so a transient reset on a big file does not
    # leave it behind for the next manual run.
    if failed and not limit_reached:
        remaining_failed = failed
        for round_no in range(1, args.retry_failed_rounds + 1):
            if not remaining_failed:
                break
            log(
                f"Retry round {round_no}/{args.retry_failed_rounds}: "
                f"{len(remaining_failed)} file(s) failed earlier, retrying before giving up."
            )
            queue = list(remaining_failed)
            remaining_failed = []
            pending = {}
            with ThreadPoolExecutor(max_workers=args.concurrency) as pool:
                for _ in range(args.concurrency):
                    if not submit_next(pool):
                        break
                while pending:
                    done, _ = wait(list(pending), return_when=FIRST_COMPLETED)
                    for future in done:
                        file_path, key = pending.pop(future)
                        try:
                            resp, elapsed = future.result()
                        except Exception as exc:
                            remaining_failed.append((file_path, key))
                            log(f"ERROR {file_path.name}: {exc} (still failing after retry round {round_no})")
                            continue
                        result = resp["result"]
                        msg_id = int(result["message_id"])
                        actual_chat = str(result["chat"]["id"])
                        index.setdefault(actual_chat, {})[key] = msg_id
                        existing_keys[key] = actual_chat
                        uploaded += 1
                        log(f"RECOVERED {key} -> chat {actual_chat}, msg {msg_id} ({elapsed:.1f}s)")
                    while len(pending) < args.concurrency:
                        if not submit_next(pool):
                            break
        failed = remaining_failed

    if uploaded:
        save_index(index_path, index)
        log(f"Wrote {uploaded} new entries to {index_path}.")

    failed_names = [p.name for p, _ in failed]
    if args.failed_list and failed_names:
        Path(args.failed_list).write_text("\n".join(failed_names) + "\n", encoding="utf-8")
        log(f"Wrote {len(failed_names)} failed file name(s) to {args.failed_list}.")

    log(f"Done. Uploaded {uploaded} new files, skipped {skipped}, failed {len(failed)}.")
    if failed:
        log(f"Failed files ({len(failed)}), rerun to retry: {', '.join(failed_names)}")
        sys.exit(1)


if __name__ == "__main__":
    main()
