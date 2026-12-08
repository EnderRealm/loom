"""Load supported journals through their existing parsers, before redaction."""
import json
import re
import subprocess
import sys
from pathlib import Path

from knowledge_store import _loom_bin

# Step types of an agy transcript_full.jsonl (docs/antigravity-session-records.md).
AGY_STEP_TYPES = ("USER_INPUT", "PLANNER_RESPONSE", "GENERIC")


def load_transcript(path: Path) -> dict:
    records = []
    with path.open(encoding="utf-8", errors="replace") as stream:
        for line in stream:
            try:
                record = json.loads(line)
            except json.JSONDecodeError:
                continue
            if isinstance(record, dict):
                records.append(record)
    if any(r.get("type") in AGY_STEP_TYPES and "step_index" in r for r in records):
        return {"session_id": path.stem, "source_runtime": "antigravity-cli",
                "records": agy_records(records)}
    if not any(r.get("format") == "cursor-store-v1" for r in records):
        return {"session_id": path.stem, "source_runtime": "claude-code", "records": records}

    # The Go parser owns journal replay and reference traversal. Never truncate
    # its result here: preprocessing redacts full values before its own cuts.
    proc = subprocess.run([_loom_bin(), "extract", "cursor-input", str(path.resolve())],
                          capture_output=True, encoding="utf-8", timeout=120)
    if proc.returncode:
        raise ValueError(f"Cursor preprocessing failed: {proc.stderr.strip()}")
    result = json.loads(proc.stdout)
    if not re.fullmatch(r"[A-Za-z0-9][A-Za-z0-9._-]{0,127}", result["session_id"]):
        raise ValueError("Cursor preprocessing returned an unsafe session id")
    result["source_runtime"] = "cursor-cli"
    for diagnostic in result.get("diagnostics") or []:
        print(f"[preprocess] Cursor diagnostic: {json.dumps(diagnostic, ensure_ascii=True)}", file=sys.stderr)
    return result


def agy_records(steps: list[dict]) -> list[dict]:
    """Recast agy steps as the Claude-shaped records preprocess() reads.

    Values pass through whole: preprocess() redacts them before its own cuts.
    A GENERIC step carries the result of the oldest call still waiting for
    one, as internal/parse/agyparse pairs them.
    """
    records = []
    pending = []
    for step in steps:
        kind = step.get("type")
        content = step.get("content") if isinstance(step.get("content"), str) else ""
        if kind == "USER_INPUT":
            match = re.search(r"<USER_REQUEST>(.*?)(?:</USER_REQUEST>|\Z)", content, re.DOTALL)
            text = match.group(1).strip() if match else content
            records.append({"type": "user", "message": {"content": text}})
        elif kind == "PLANNER_RESPONSE":
            blocks = [{"type": "text", "text": content}] if content else []
            for i, call in enumerate(step.get("tool_calls") or []):
                if not isinstance(call, dict):
                    continue
                call_id = f"{step.get('step_index')}.{i}"
                name, args = call.get("name"), call.get("args")
                if not isinstance(name, str):
                    name = "?"
                if name == "run_command" and isinstance(args, dict):
                    name, args = "Bash", {"command": args.get("CommandLine", "")}
                blocks.append({"type": "tool_use", "id": call_id, "name": name, "input": args})
                pending.append(call_id)
            records.append({"type": "assistant", "message": {"content": blocks}})
        elif kind == "GENERIC" and pending:
            is_error = step.get("status") == "ERROR" or bool(step.get("error"))
            result = content or step.get("error") or ""
            records.append({"type": "user", "message": {"content": [{
                "type": "tool_result", "tool_use_id": pending.pop(0),
                "content": result, "is_error": is_error}]}})
    return records
