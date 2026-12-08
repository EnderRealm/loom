#!/usr/bin/env python3
"""Truth extractor — runs the truth-extractor prompt against a session artifact
via the claude CLI, parses the output, and compares to hand-written reference
truths in knowledge/truths/<scope>/.

Usage:
    ./extract.py --input <session.md> [--scope forge|auto] [--project-path .]
                 [--model haiku] [--threshold 0.5]

`--scope auto` resolves the scope from --project-path via the repo's
`.loom-project` marker (see resolve_project.py).

`--scope` names the project the *session* ran in, which is not always the
project its truths are about: a loom session routinely produces a truth about
tk. Candidates were filed under --scope regardless of the `scope:` they
declared, which left the store with files sitting in a directory their own
frontmatter disagreed with. Each candidate is now routed by its declared scope
when the store has a directory for it (route_candidate_scope); one that cannot
be routed stays under --scope carrying `scope_mismatch:` for a human. See
docs/knowledge-scopes.md.
"""
from __future__ import annotations

import argparse
import json
import os
import re
import subprocess
import sys
import tempfile
import time
from collections import Counter
from datetime import date, datetime
from pathlib import Path

LOOM_ROOT = Path(__file__).resolve().parent.parent
SUMMARIZER_PATH = LOOM_ROOT / "extractors" / "summarizer.md"

# Import the pre-processor (sibling module)
sys.path.insert(0, str(LOOM_ROOT / "extractors"))
from knowledge_store import (StoreWriteError, append_change, apply_changes,
                             knowledge_root, write_change)
from preprocess import preprocess as preprocess_jsonl
from transcript import load_transcript
from redact import log_redaction, redact, redact_with_report
from resolve_project import (NAME_PATTERN, describe as describe_project,
                             resolve_project)

# Knowledge store lives outside the loom repo so it survives reinstalls and
# accumulates across projects. Eval fixtures stay in-repo as test data. Resolved
# by the client, so this run's paths are under the store loom writes.
KNOWLEDGE_ROOT = knowledge_root()
CLAUDE_BIN = "/opt/homebrew/bin/claude"
CODEX_BIN = "/opt/homebrew/bin/codex"
EXAMPLE_DELIMITER = "\n\n===REFERENCE-EXAMPLE===\n\n"

# The markers the prompts substitute their untrusted regions between — the
# transcript, and the few-shot block. The prompt files hold the same literals;
# fence_input neutralizes them in whatever is substituted. Case-insensitive:
# the markers are the prompt's, but the text being fenced is the transcript's,
# and `</SESSION-INPUT>` reads as a delimiter to a model.
FENCE_RE = re.compile(r"</?(?:session-input|reference-example)>", re.IGNORECASE)

# Per-type configuration: prompt, directories, sentinel.
# `candidates` mirrors the validated tree's type-first layout
# (_candidates/truths/<scope>/, _candidates/decisions/<scope>/) so the same
# scope hierarchy applies on both sides of the human-review gate.
TYPE_CONFIG = {
    "truth": {
        "prompt": LOOM_ROOT / "extractors" / "truth-extractor.md",
        "training": KNOWLEDGE_ROOT / "truths",
        "candidates": KNOWLEDGE_ROOT / "_candidates" / "truths",
        "eval": LOOM_ROOT / "knowledge" / "truths-eval",
        "sentinel": "===END-OF-TRUTH===",
    },
    "decision": {
        "prompt": LOOM_ROOT / "extractors" / "decision-extractor.md",
        "training": KNOWLEDGE_ROOT / "decisions",
        "candidates": KNOWLEDGE_ROOT / "_candidates" / "decisions",
        "eval": LOOM_ROOT / "knowledge" / "decisions-eval",
        "sentinel": "===END-OF-DECISION===",
    },
}

# Where a truth-extractor artifact can be filed, by its `destination:`. A truth
# is reviewed for promotion into truths/ and lands in the truth type's
# candidates tree; a ticket is reviewed for filing into tk and lands in
# _candidates/tickets/. Both are review queues — nothing reaches tk without a
# human, because the ticket store is shared and replicated to every machine and
# an LLM classification is not a filing decision. See
# docs/candidate-destinations.md.
DESTINATIONS = ("truth", "ticket")

# The tk ticket types a ticket candidate may ask to be filed as: `tk create -t`
# also accepts epic, which no single finding is.
TICKET_TYPES = ("bug", "feature")

# A truth's optional `kind:`. Absent (or empty) is an ordinary truth. `measured`
# is a process finding the session derived by measuring its own artifacts, and
# its three signals are enforced as sections rather than left to the model's
# judgement. Any other value is dropped, not read as ordinary: an unknown kind
# is a shape this process cannot check, and filing it would hand a reviewer a
# claim to a class nothing vetted. See docs/candidate-destinations.md.
MEASURED_KIND = "measured"
TRUTH_KINDS = (MEASURED_KIND,)

# The sections a measured truth carries besides Claim and How to verify, as
# parse_truth keys and the headings the prompt names: what was believed
# beforehand, the measurement that contradicted it, and where it holds past the
# ticket that produced it.
MEASURED_SECTIONS = (
    ("hypothesis", "Hypothesis"),
    ("measurement", "Measurement"),
    ("applies_beyond", "Applies beyond"),
)

# A Measurement must carry a re-runnable command: a non-empty fenced block, or
# an inline code span of at least two words (`wc -l x`, not a bare `x.py`).
MEASUREMENT_FENCE_RE = re.compile(r"```[^\n]*\n(.*?)```", re.DOTALL)
MEASUREMENT_INLINE_RE = re.compile(r"`([^`\n]+)`")
# ...and the numbers it produced, outside the code: a digit inside the command
# (`HEAD~1`, `head -20`) is not a result. A standalone number token (`1,200`,
# `47%`, `3.5`), so a sha (`a1fd6f5`) or a version (`v2`) in the prose is not
# one either, and an ordered-list marker (`1.`, `2)`) is removed before the
# search: a numbered list of steps states no result.
MEASUREMENT_NUMBER_RE = re.compile(r"(?<![\w.])\d[\d,.]*%?(?!\w)")
MEASUREMENT_LIST_MARKER_RE = re.compile(r"^[ \t]*\d+[.)][ \t]+", re.MULTILINE)

STOPWORDS = set("a an and are as at be but by for from has have if in is it of on or that the this to was were will with not no which when where who why how into over under across between".split())

INPUT_GUIDANCE_SUMMARY = """You will receive a session artifact. Most often it is a markdown summary with a frontmatter block (project, session_id, date) and sections like `### Overview`, `### Decisions`, `### Problems`, `### Discoveries`. Those sections tell you where to look — `### Discoveries` and `### Problems` for observed behavior, `### Decisions` for choices and their reasoning.

`### Outcome` holds the session's self-assessment of what landed vs what didn't."""

INPUT_GUIDANCE_RAW = """You will receive a **pre-processed conversation transcript** from a supported agent session. The format uses labeled blocks:

- **ASSISTANT:** — Claude's visible analysis, recommendations, and discoveries. Look here for architectural claims, root cause analyses, mechanism descriptions, and corrections ("I had that wrong", "this means...").
- **USER:** — Human input. Short messages are decisions/corrections ("no", "Let's do B", "that's wrong"). Longer blocks may be skill prompts or injected context — skim those for structure but don't extract candidates from boilerplate.
- **TOOL:** — One-line summaries of tool calls (e.g., `TOOL: Grep("pattern" in path)`). These show what was investigated.
- **RESULT:** — Tool output, truncated. Sometimes carries the specific evidence a claim would need (grep counts, error messages, file contents).
- **ERROR:** — Tool failures. These often precede a root-cause analysis in the next ASSISTANT block.

Places where candidates tend to surface:

1. **Corrections/reversals**: "I had that wrong", "actually it's X not Y", "Option A would have broken...".
2. **Root cause chains**: multiple errors → investigation → a single stated root cause.
3. **User pushback**: when the user says "no" or redirects, the new direction sometimes names a constraint.
4. **Evidence-backed claims**: an ASSISTANT block that cites specific file paths, line numbers, grep counts, or commit shas and draws a conclusion from them.
5. **Architecture statements**: "X is designed as Y", "agents are stateless text processors", "the dist bundle is what runs, not the source".
6. **Self-measurement**: TOOL/RESULT blocks where the session measured its own output (diff stats, file comparisons, counts), followed by an ASSISTANT block revising what was believed before — a candidate for a measured truth.

Finding one of these tells you where to look. It does not settle whether the candidate passes the tests above.

Unlike summaries, raw transcripts do NOT have curated `### Discoveries` sections. You must find the signal in the conversation flow. Expect more noise."""


def load_reference_truths_from(scope_dir: Path, label: str = "reference examples") -> list[dict]:
    if not scope_dir.exists():
        return []
    truths = []
    counts = Counter()
    chars = 0
    for path in sorted(scope_dir.glob("*.md")):
        if path.name.startswith("_"):
            continue
        # Policy enforcement point: a reference example is itself
        # transcript-derived, and the store predates this rule and is
        # hand-editable, so it is redacted on load rather than at the one use we
        # remember — the few-shot block goes to a provider.
        # See docs/transcript-trust-and-redaction.md.
        text, found, n = redact_with_report(path.read_text())
        truth = parse_truth(text, source=str(path))
        # A deprecated truth is one a human judged false, with the command output
        # of its demotion recorded on it: not an example to imitate, and not text
        # for a provider. A file with no status is left out too, though the Go
        # loader reads it as validated by location: only a stated status counts
        # toward what leaves the store.
        if truth.get("status") != "validated":
            continue
        counts.update(found)
        chars += n
        truths.append(truth)
    log_redaction(label, counts, chars)
    return truths


def parse_truth(text: str, source: str = "") -> dict:
    text = text.strip()
    fm_match = re.match(r"^---\n(.*?)\n---\n(.*)$", text, re.DOTALL)
    if not fm_match:
        return {"source": source, "valid": False, "error": "no frontmatter", "raw": text}
    fm_text, body = fm_match.groups()

    frontmatter = {}
    for line in fm_text.splitlines():
        if ":" in line and not line.startswith(" ") and not line.startswith("-") and not line.startswith("\t"):
            key, _, value = line.partition(":")
            frontmatter[key.strip()] = value.strip()

    sections = {}
    current = None
    buf = []
    for line in body.splitlines():
        if line.startswith("## "):
            if current is not None:
                sections[current] = "\n".join(buf).strip()
            current = line[3:].strip().lower().replace(" ", "_")
            buf = []
        else:
            buf.append(line)
    if current is not None:
        sections[current] = "\n".join(buf).strip()

    evidence_paths = re.findall(r"path:\s*(\S+)", fm_text)
    evidence_commits = re.findall(r"commit:\s*(\S+)", fm_text)
    # Extract source session IDs (may be multiple in the sources: block)
    source_sessions = re.findall(r"session:\s*(\S+)", fm_text)

    has_verify = bool(sections.get("how_to_verify"))
    has_claim = bool(sections.get("claim"))
    has_choice = bool(sections.get("choice"))
    has_rationale = bool(sections.get("rationale"))
    has_problem = bool(sections.get("problem"))

    # Valid if it has id + truth sections (claim+verify), decision sections
    # (choice+rationale) or, on a ticket-destined artifact, a problem section.
    # Whether a truth-extractor artifact has the shape its destination needs is
    # split_destinations's call.
    is_truth = has_claim and has_verify
    is_decision = has_choice and has_rationale
    is_ticket = has_problem and frontmatter.get("destination") == "ticket"
    has_content = is_truth or is_decision or is_ticket

    # Validation: hard requirements vs warnings
    warnings = []
    if not frontmatter.get("scope"):
        warnings.append("missing scope")
    if not frontmatter.get("type"):
        warnings.append("missing type")
    if not frontmatter.get("status"):
        warnings.append("missing status")
    if not evidence_paths and not evidence_commits:
        warnings.append("no evidence (no path: or commit: entries)")
    if not source_sessions:
        warnings.append("no source session")
    if not frontmatter.get("verified_at"):
        warnings.append("missing verified_at")

    evidence_count = len(evidence_paths) + len(evidence_commits)

    return {
        "source": source,
        "valid": has_content and bool(frontmatter.get("id")),
        "id": frontmatter.get("id", ""),
        "title": frontmatter.get("title", ""),
        "scope": frontmatter.get("scope", ""),
        "type": frontmatter.get("type", ""),
        "destination": frontmatter.get("destination", ""),
        "ticket_type": frontmatter.get("ticket_type", ""),
        "kind": frontmatter.get("kind", ""),
        "status": frontmatter.get("status", ""),
        "claim": sections.get("claim", "") or sections.get("choice", ""),
        "problem": sections.get("problem", ""),
        "verify": sections.get("how_to_verify", ""),
        "why": sections.get("why_it_matters", ""),
        "choice": sections.get("choice", ""),
        "alternatives": sections.get("alternatives", ""),
        "rationale": sections.get("rationale", ""),
        "principle": sections.get("principle", ""),
        **{key: sections.get(key, "") for key, _ in MEASURED_SECTIONS},
        "evidence_paths": evidence_paths,
        "evidence_commits": evidence_commits,
        "evidence_count": evidence_count,
        "source_sessions": source_sessions,
        "warnings": warnings,
        "raw": text,
    }


def _extract_session_id(input_path: Path) -> str:
    """Extract a session ID from the input file.

    For summaries: parse session_id from YAML frontmatter.
    For raw jsonl: the filename (minus extension) IS the session ID.
    """
    name = input_path.stem  # e.g. "c7dbbcca-forge-apr07" or "c7dbbcca-cceb-452b-aafd-993eb791e230"
    if str(input_path).endswith(".jsonl"):
        return name  # full UUID is the session ID

    # Summary: try frontmatter first
    try:
        for line in input_path.read_text().splitlines()[:20]:
            if line.startswith("session_id:"):
                return line.split(":", 1)[1].strip().strip('"\'')
    except Exception:
        pass

    # Fallback: first segment of filename (before first dash-separated label)
    # e.g. "c7dbbcca-forge-apr07" → "c7dbbcca"
    parts = name.split("-")
    if parts:
        return parts[0]
    return ""


def fence_input(text: str) -> str:
    """Defang the prompt's delimiters inside the text substituted between them.

    The prompts substitute a transcript between `<session-input>` markers and
    the few-shot block between `<reference-example>` markers, and both are
    ordinary text that can contain either marker — a closing one would put
    whatever follows it outside the span the prompt declares untrusted. The
    defanged form is visible rather than a lookalike character, so a reader sees
    what the text actually said.

    This covers the two spans of substituted text, not every substitution the
    template makes: `{SESSION_ID}` is a loom-derived id and does not pass
    through here. See docs/transcript-trust-and-redaction.md.
    """
    return FENCE_RE.sub(lambda m: "<\\" + m.group(0)[1:], text)


def build_prompt(template: str, refs: list[dict], input_text: str, today: str, input_format: str = "summary", session_id: str = "") -> str:
    # Reference examples are transcript-derived too: fenced for the same reason
    # they are redacted, so a marker in a promoted truth cannot close the span.
    ref_block = fence_input(EXAMPLE_DELIMITER.join(r["raw"] for r in refs))
    guidance = INPUT_GUIDANCE_RAW if input_format == "raw" else INPUT_GUIDANCE_SUMMARY
    session_value = redact(session_id) if session_id else "<session uuid from input frontmatter>"
    return (
        template
        .replace("{INPUT_GUIDANCE}", guidance)
        .replace("{REFERENCE_EXAMPLES}", ref_block)
        .replace("{SESSION_ID}", session_value)
        .replace("{INPUT}", fence_input(input_text))
        .replace("{TODAY}", today)
    )


def machinery_dir() -> Path:
    """The cwd every claude -p call runs in: $LOOM_HOME/machinery, else
    ~/.loom/machinery, resolved per call and unexpanded as knowledge_root is.
    Claude Code files a transcript under its cwd's project slug, so launchd's
    `/` put these runs under project `-`; a dedicated directory files them as
    loom's machinery, separate from any project's sessions. Empty, so no
    repo's CLAUDE.md reaches the prompt. See docs/attribution-stamps.md."""
    home = os.environ.get("LOOM_HOME")
    return (Path(home) if home else Path.home() / ".loom") / "machinery"


def call_claude(prompt: str, model: str) -> str:
    """Call the claude CLI non-interactively, with no tools. Returns its stdout.

    Every call through here is text in, text out — the transcript arrives on
    stdin and candidates come back on stdout — so the agent needs no tools and
    is given none. Both flags are load-bearing and neither implies the other:
    --tools "" drops the built-in set, and the MCP servers survive it. Those
    are the wider exposure, since a stdio server runs in its client's process
    tree at the client's privilege and this client is an unattended
    LaunchAgent. The transcript is untrusted input (see
    docs/transcript-trust-and-redaction.md), which is what makes handing it to
    a tool-enabled agent worth refusing.
    """
    cwd = machinery_dir()
    cwd.mkdir(parents=True, exist_ok=True)
    try:
        proc = subprocess.run(
            [
                CLAUDE_BIN, "-p", "--model", model,
                "--tools", "",
                # The empty server set --strict-mcp-config then confines the
                # session to; without a config there is nothing to be strict about.
                "--strict-mcp-config", "--mcp-config", '{"mcpServers":{}}',
            ],
            input=prompt,
            capture_output=True,
            text=True,
            check=False,
            cwd=cwd,
            # The Go trigger bounds nothing per extraction, so a wedged CLI
            # would otherwise hold the unattended sweep until a restart.
            timeout=900,
        )
    except subprocess.TimeoutExpired as e:
        sys.stderr.write(f"claude CLI timed out after {e.timeout:g}s\n")
        sys.exit(2)
    if proc.returncode != 0:
        sys.stderr.write(f"claude CLI failed (exit {proc.returncode}):\n{proc.stderr}\n")
        sys.exit(2)
    return proc.stdout


def call_codex(prompt: str, model: str, reasoning: str = "medium") -> str:
    """Call codex exec non-interactively. Returns the agent's final message."""
    with tempfile.NamedTemporaryFile(mode="w", suffix=".txt", delete=False) as tmp:
        out_path = tmp.name
    try:
        cmd = [
            CODEX_BIN, "exec",
            "--skip-git-repo-check",
            "--sandbox", "read-only",
            "--ephemeral",
            "-o", out_path,
            "-c", f"model_reasoning_effort={reasoning}",
        ]
        if model and model != "default":
            cmd.extend(["-m", model])
        proc = subprocess.run(
            cmd,
            input=prompt,
            capture_output=True,
            text=True,
            check=False,
            timeout=900,
        )
        if proc.returncode != 0:
            sys.stderr.write(f"codex exec failed (exit {proc.returncode}):\n{proc.stderr[-2000:]}\n")
            sys.exit(2)
        try:
            with open(out_path) as f:
                return f.read()
        except FileNotFoundError:
            sys.stderr.write(f"codex exec produced no output file at {out_path}\nstdout tail:\n{proc.stdout[-2000:]}\n")
            sys.exit(2)
    finally:
        try:
            os.unlink(out_path)
        except FileNotFoundError:
            pass


def call_llm(prompt: str, provider: str, model: str, reasoning: str = "medium") -> str:
    if provider == "codex":
        return call_codex(prompt, model, reasoning)
    return call_claude(prompt, model)


def parse_output(text: str, sentinel: str = "===END-OF-TRUTH===") -> list[dict]:
    text = text.strip()
    if text in ("NO_TRUTHS", "NO_DECISIONS"):
        return []
    # Tolerate model preambles, trailing commentary, or markdown code fences
    # around the output. Extract each `---\n...\n---\n<body>` block individually
    # via regex, regardless of the sentinel.
    escaped_sentinel = re.escape(sentinel)
    truth_pattern = re.compile(
        rf"(?:^|\n)---\n(.*?)\n---\n(.*?)(?=\n---\n|\n{escaped_sentinel}|\Z)",
        re.DOTALL,
    )
    results = []
    for fm_match in truth_pattern.finditer(text):
        fm_text = fm_match.group(1)
        body = fm_match.group(2)
        # Strip trailing sentinel if present
        body = re.sub(rf"\n?{escaped_sentinel}\s*$", "", body)
        chunk = f"---\n{fm_text}\n---\n{body}"
        results.append(parse_truth(chunk))
    return results


def inject_frontmatter(raw: str, fields: dict) -> str:
    """Set fields in a candidate's `---` frontmatter block, each exactly once.

    Every top-level occurrence of an injected key is dropped, along with the
    indented, `-` or blank continuation lines of its block value, and the
    injected value is appended once at the end. The injected value therefore
    overrides the model's (e.g., a model-emitted `status: validated` becomes
    `status: candidate`) without writing a duplicate key, which strict YAML
    loaders reject. Line-anchored at column 0, so a nested or prose occurrence
    of the key is untouched.
    """
    m = re.match(r"^---\n(.*?)\n---\n(.*)$", raw, re.DOTALL)
    if not m:
        return raw
    fm, body = m.group(1), m.group(2)
    # The YAML spellings SCOPE_MISMATCH_ENTRY_RE accepts for a top-level key:
    # bare, quoted, space before the colon.
    key_re = re.compile(r"^[\"']?(?:" + "|".join(re.escape(k) for k in fields)
                        + r")[\"']?[ \t]*:")
    lines = []
    dropping = False
    for ln in fm.split("\n"):
        if dropping and ln[:1] in ("", " ", "\t", "-"):
            continue
        dropping = bool(key_re.match(ln))
        if not dropping:
            lines.append(ln)
    lines.extend(f"{k}: {v}" for k, v in fields.items())
    fm = "\n".join(lines)
    return f"---\n{fm}\n---\n{body}"


def override_source_sessions(raw: str, session_id: str) -> str:
    """Force every `session:` key in the frontmatter to the authoritative id.

    Model-emitted session ids are unreliable (hallucinated slugs instead of the
    real UUID), so the id derived from the input file is authoritative. Only the
    `sources:` block carries `session:` keys in practice; the body is never
    touched. If the model omitted the sources block entirely, append a minimal
    one so the candidate still cites its source.
    """
    if not session_id:
        return raw
    m = re.match(r"^---\n(.*?)\n---\n(.*)$", raw, re.DOTALL)
    if not m:
        return raw
    fm, body = m.group(1), m.group(2)
    # Anchored to line start so `session:` inside prose values (e.g. an
    # evidence note) is never rewritten.
    key_pattern = re.compile(r"^(\s*-?\s*session:[ \t]*)\S+", re.MULTILINE)
    if key_pattern.search(fm):
        fm = key_pattern.sub(lambda m: m.group(1) + session_id, fm)
    else:
        fm = f"{fm}\nsources:\n  - session: {session_id}"
    return f"---\n{fm}\n---\n{body}"


# A candidate id becomes a filename, and it comes from model output steered by
# a transcript this process did not author — one that reaches the extractor
# unattended from any machine holding a receiver token. Bound it to a single
# conservative path segment so no `../` in an id can place a write outside the
# candidates directory.
# `\Z`, not `$`: `$` would also match before a trailing newline.
CANDIDATE_ID_RE = re.compile(r"^[A-Za-z0-9][A-Za-z0-9._-]{0,120}\Z")

# Git's commit confirmation line, e.g. "[main 2bbeb99] [loom/x-1a2b] Subject".
# Mirrors commitLineRe in internal/summaries/commits.go — keep the two in step.
# Requiring the line establishes that the transcript *recorded* a commit, which
# a bare scan for `[id]`-shaped tokens does not: a transcript is thick with
# prose mentions and quoted file contents. It says nothing about the client
# being honest — a transcript is fully client-authored and reaches us on a
# receiver token, so a citation inherits the transcript's trust level.
COMMIT_LINE_RE = re.compile(r"^\[(.+) ([0-9a-f]{7,40})\] (.+)$")

# The ticket marker is the `[...]` prefix of the commit subject.
COMMIT_MARKER_RE = re.compile(r"^\[([^\[\]]+)\]")

# A ticket id derived this way reaches frontmatter from a transcript this
# process did not author — the same threat model as CANDIDATE_ID_RE. Require a
# namespaced `<project>/<slug>` on a conservative charset (no whitespace, colon,
# newline or bracket), which also stops git's own `[main 2bbeb99]` bracket from
# ever reading as a marker. The namespace admits tk's reserved Root namespace
# `_root` as the one alternative to a name starting alphanumeric — that exact
# literal, not any leading underscore. Mirrors ticketIDPattern in
# internal/extract/retrospect.go; keep the two in step. A Root id is a ticket
# citation only: NAME_PATTERN, which gates a scope, is untouched, because Root
# has no repository and is never a scope.
# `\Z`, not `$`: `$` would also match before a trailing newline.
TICKET_ID_RE = re.compile(r"^(?:_root|[A-Za-z0-9][A-Za-z0-9._-]{0,60})/[A-Za-z0-9][A-Za-z0-9._-]{0,60}\Z")

# Any frontmatter line carrying a `ticket:` key, list entry or not. YAML also
# accepts a quoted key and whitespace before the colon, so `- "ticket" : x` has
# to read as the same key.
TICKET_ENTRY_RE = re.compile(r"^[ \t]*-?[ \t]*[\"']?ticket[\"']?[ \t]*:")

# Any frontmatter line carrying a `scope_mismatch:` key, in the same YAML
# spellings TICKET_ENTRY_RE accepts. The key is this process's routing verdict,
# so a model-emitted one is dropped before the verdict is injected: it would
# otherwise reach a reviewer as if this process had raised it.
SCOPE_MISMATCH_ENTRY_RE = re.compile(r"^[ \t]*-?[ \t]*[\"']?scope_mismatch[\"']?[ \t]*:")

# Every derived id appends a line to every candidate the run emits, and a
# client can author as many distinct commit confirmation lines as it likes.
# Bound the collection the way the rest of this path bounds transcript-derived
# values (CANDIDATE_ID_RE's length, preprocess.py's result truncation).
MAX_SOURCE_TICKETS = 32


def _ticket_ids_from_jsonl(path: Path, records: list[dict] | None = None) -> list[str]:
    """Scan a raw session jsonl for ticket ids in git commit confirmations."""
    ids: list[str] = []
    seen: set[str] = set()
    rejected: set[str] = set()
    bash_tool_use_ids: set[str] = set()
    if records is None:
        records = load_transcript(path)["records"]
    for record in records:
        rtype = record.get("type", "")
        if rtype not in ("assistant", "user"):
            continue
        message = record.get("message")
        content = message.get("content") if isinstance(message, dict) else None
        if not isinstance(content, list):
            continue
        for block in content:
            if not isinstance(block, dict):
                continue
            btype = block.get("type", "")
            if rtype == "assistant" and btype == "tool_use":
                if block.get("name") == "Bash" and isinstance(block.get("id"), str):
                    bash_tool_use_ids.add(block["id"])
                continue
            # Only Bash results carry git output; a commit-shaped line in
            # any other tool's result is quoted text, not a commit.
            if rtype != "user" or btype != "tool_result":
                continue
            if block.get("tool_use_id") not in bash_tool_use_ids:
                continue
            text = block.get("content", "")
            # Same part shapes preprocess.py's _process_user normalizes:
            # text blocks and bare strings.
            if isinstance(text, list):
                parts = []
                for part in text:
                    if isinstance(part, dict) and part.get("type") == "text":
                        parts.append(part.get("text", ""))
                    elif isinstance(part, str):
                        parts.append(part)
                text = "\n".join(parts)
            if not isinstance(text, str):
                continue
            for line in text.split("\n"):
                commit = COMMIT_LINE_RE.match(line.strip())
                if not commit:
                    continue
                marker = COMMIT_MARKER_RE.match(commit.group(3))
                if not marker:
                    continue
                ticket_id = marker.group(1)
                if not TICKET_ID_RE.match(ticket_id):
                    # Say so rather than dropping it silently: otherwise a
                    # session whose markers were all rejected logs exactly
                    # like one that committed nothing, and the transcript
                    # is the only evidence on an unattended path.
                    if ticket_id not in rejected:
                        rejected.add(ticket_id)
                        print(f"[extract] warning: ignoring malformed ticket "
                              f"marker {ticket_id[:80]!r}", file=sys.stderr)
                    continue
                if ticket_id in seen:
                    continue
                seen.add(ticket_id)
                ids.append(ticket_id)
                if len(ids) >= MAX_SOURCE_TICKETS:
                    print(f"[extract] warning: {path} hit the "
                          f"{MAX_SOURCE_TICKETS}-ticket cap — later ids ignored",
                          file=sys.stderr)
                    return ids
    return ids


def extract_ticket_ids(input_path: Path, records: list[dict] | None = None) -> list[str]:
    """Ticket ids cited by the commits an input session landed, first seen first.

    Only raw jsonl carries commit data, so the caller gates on the resolved
    input format rather than this function re-deriving it. Read from the jsonl
    rather than preprocess.py's output because that truncates non-error tool
    results to 500 chars and git hooks print preamble, so a commit confirmation
    can fall outside that window.

    Never raises: extraction of knowledge must not be lost because a citation
    could not be derived, so an unreadable file or an unexpected record shape
    degrades to no ticket ids.
    """
    try:
        return _ticket_ids_from_jsonl(input_path, records)
    except Exception as e:
        print(f"[extract] warning: could not derive ticket ids from {input_path}: {e}",
              file=sys.stderr)
        return []


def inject_source_tickets(raw: str, ticket_ids: list[str]) -> str:
    """Add one `ticket:` entry to the frontmatter `sources:` block per id.

    The ids are derived from the session's own git commit confirmation lines,
    so — like `override_source_sessions` — they are authoritative: any
    model-emitted `ticket:` *list entry* is dropped, including when the
    derivation yielded nothing. That is the common case, not the rare one (a
    session that landed no commits), and it is exactly where an unvalidated
    model-emitted id would otherwise survive into the store. The strip covers
    the block-sequence spellings YAML accepts for the key (bare, quoted,
    space before the colon) — not a flow mapping like `- {ticket: x}`, which
    neither template invites and which no reader parses today.

    This keeps the *field* trustworthy; it is not a trust boundary on the
    artifact's citations. `knowledge.Rank` (internal/knowledge/relevant.go)
    tests citation by plain substring over the whole body, so a model set on a
    `--for-ticket` hit can simply name the id in its claim prose, key or no
    key. What actually bounds that is promotion: `Rank` skips anything not
    `status: validated`, so a forged citation has to clear a human first.

    Entries land at the end of the `sources:` block rather than the end of the
    frontmatter, because `sources:` is followed by top-level keys in both
    extractor templates (`related:` then `verified_at:` for truths,
    `recorded_at:` for decisions).
    """
    m = re.match(r"^---\n(.*?)\n---\n(.*)$", raw, re.DOTALL)
    if not m:
        return raw
    fm, body = m.group(1), m.group(2)
    # Line-anchored, so `ticket:` inside a prose value (e.g. an evidence note)
    # is never dropped.
    lines = [ln for ln in fm.split("\n") if not TICKET_ENTRY_RE.match(ln)]
    if ticket_ids:
        entries = [f"  - ticket: {t}" for t in ticket_ids]
        # The last `sources:`, not the first: `override_source_sessions`
        # appends its own block whenever the model's frontmatter carries no
        # `session:` key (including under a model-emitted `sources: []`), and
        # the block holding the session id is the one these entries belong in.
        sources_at = next((i for i in range(len(lines) - 1, -1, -1)
                           if lines[i].startswith("sources:")), None)
        if sources_at is None:
            lines.append("sources:")
            lines.extend(entries)
        else:
            # Insert at the end of the block's items: the frontmatter carries
            # top-level keys after `sources:`, and no top-level key can begin
            # with `-`, so a flush-left sequence item still reads as one.
            end = sources_at + 1
            while end < len(lines) and lines[end][:1] in (" ", "\t", "-"):
                end += 1
            lines[end:end] = entries
    fm = "\n".join(lines)
    return f"---\n{fm}\n---\n{body}"


def strip_scope_mismatch(raw: str) -> str:
    """Drop every model-emitted `scope_mismatch:` key from the frontmatter.

    `inject_frontmatter` replaces the key only on a candidate filed somewhere
    other than the scope it declares, so without this a model-emitted key
    survives verbatim on a candidate that routed cleanly and tells a reviewer —
    the TUI renders the body as written — that this process flagged a
    correctly-filed candidate. Dropped whether or not a verdict follows, the way
    `inject_source_tickets` drops model-emitted `ticket:` entries.
    """
    m = re.match(r"^---\n(.*?)\n---\n(.*)$", raw, re.DOTALL)
    if not m:
        return raw
    fm, body = m.group(1), m.group(2)
    # Line-anchored, so `scope_mismatch:` inside a prose value is never dropped.
    fm = "\n".join(ln for ln in fm.split("\n") if not SCOPE_MISMATCH_ENTRY_RE.match(ln))
    return f"---\n{fm}\n---\n{body}"


# How much of a rejected or re-scoped name a note or a frontmatter value may
# carry. The declared scope is model output steered by a transcript this process
# did not author — the CANDIDATE_ID_RE threat model — and `scope_mismatch:`
# lands in a file a human reads, so it is bounded and reduced to one
# conservative token rather than echoed whole.
SCOPE_ECHO_LIMIT = 60

# What a declaration carrying a credential is echoed as instead. The charset
# reduction below would mangle `[REDACTED:<kind>]` into something that no longer
# reads as a marker, and a credential's shape is the evidence a reader needs —
# its bytes are not, the reasoning redact.py's `bearer` rows already state.
SCOPE_ECHO_REDACTED = "redacted"


def echo_scope(declared: str) -> str:
    """A declared scope, safe to put in a note or a frontmatter value.

    The one place a declaration becomes text this process prints or stores, so
    every echo is bounded and credential-free by construction. Redaction runs
    before the truncation: a cut at SCOPE_ECHO_LIMIT can split a credential and
    leave a head no pattern claims. A cut is marked, the way resolve_project.py
    marks a truncated marker value: unmarked, a long declaration reaches a
    reviewer as a plausible, well-formed, different scope name.
    """
    if redact(declared) != declared:
        return SCOPE_ECHO_REDACTED
    echoed = re.sub(r"[^A-Za-z0-9._-]", "_", declared[:SCOPE_ECHO_LIMIT])
    if len(declared) > SCOPE_ECHO_LIMIT:
        echoed += "..."
    return echoed


# The longest declaration this process hands to the filesystem. A path component
# past the filesystem's NAME_MAX — 255 bytes on APFS and ext4 — makes the lookup
# in route_candidate_scope raise ENAMETOOLONG rather than report absence, and
# pathlib does not swallow that errno, so an unbounded declaration is a crash
# channel for model output. NAME_PATTERN's charset is ASCII, so a declaration
# that reaches the bound is one byte per character. The rule belongs to this call
# site — it is not a tightening of the shared name pattern, which stays unbounded
# on both sides — and a name this long is no more a scope than a mis-cased one.
SCOPE_NAME_LIMIT = 255


def route_candidate_scope(declared: str, requested: str,
                          truths_root: Path) -> tuple[str, str, str]:
    """The scope a candidate is filed under, the note explaining why — "" when
    there is nothing to say — and the echo to flag the candidate with, "" when it
    is filed under the scope it declares.

    The declared scope names the project the truth is *about*, which is not the
    project the session ran in whenever a session in one repo discovers
    something about another. Filing by the declaration is what keeps a
    candidate's `scope:` and its parent directory in agreement, which
    truths/_schema.md requires.

    Gated on `truths/<declared>/` existing, the same gate the sweep applies
    (`scopeInStore` in internal/extract/scope.go): the store's write path
    creates parent directories, so an ungated route would silently onboard a
    scope nobody opted into. A declaration this store has no scope for keeps the
    candidate where it was requested — visible, and re-scopable by hand.
    """
    if not declared or declared == requested:
        return requested, "", ""
    # Every rejection note reaches stderr, which loom ships in transcripts, and
    # --json-out, so none echoes the declaration itself. The routing branch is
    # the exception: it names a scope the store already holds a directory for.
    echoed = echo_scope(declared)
    if not NAME_PATTERN.match(declared) or len(declared) > SCOPE_NAME_LIMIT:
        # Before it can become a path segment: the same reason resolve_project.py
        # holds a marker's value to this pattern, plus SCOPE_NAME_LIMIT so the
        # lookup below is never handed a name the filesystem refuses to answer for.
        return requested, (f"declared scope {echoed!r} is not a usable "
                           f"scope name — filed under {requested}, needs re-scoping"), echoed
    try:
        in_store = (truths_root / declared).is_dir()
    except OSError as e:
        # Belt and braces with the bound above, for the limits it does not know
        # about (an eCryptfs component stops at 143): a lookup that errored is
        # not an answer about the directory, and the declaration is model output,
        # so the candidate stays put and says so. Only the errno's own text is
        # echoed — OSError's str() carries the filename, unsanitized.
        return requested, (f"declared scope {echoed!r} could not be checked "
                           f"({e.strerror}) — filed under {requested}, "
                           f"needs re-scoping"), echoed
    if in_store:
        note = f"declares scope {declared}, not {requested} — filed under {declared}"
        return declared, note, ""
    return requested, (f"declares scope {echoed!r}, which the store has no "
                       f"{truths_root.name}/{echoed}/ for — filed under {requested}, "
                       f"needs re-scoping"), echoed


def emit_candidates(candidates: list[dict], base_dir: Path, scope: str,
                    provider: str, model: str, reasoning: str | None,
                    session_id: str, ticket_ids: list[str],
                    truths_root: Path) -> tuple[list[dict], Counter]:
    """Build the write for each valid candidate: base_dir/<scope>/<id>--<timestamp>.md,
    with the scope routed per candidate (route_candidate_scope) rather than fixed
    at `scope` for the run. Returns the changes and the count filed per scope.

    Adds `status: candidate`, `extracted_at`, `extracted_by` to frontmatter, plus
    `scope_mismatch: <declared>` on a candidate filed somewhere other than the
    scope it declares. That key is the reviewer's only channel: the Go side
    derives an artifact's scope from its directory and parses no scope out of
    frontmatter, and the TUI's detail view renders the body verbatim.
    Filename suffix is the wall-clock timestamp at run start, so a re-run on
    the same session produces a sibling rather than overwriting. Candidates
    whose id isn't a safe filename are skipped with a warning.

    The changes are handed to the knowledge store rather than written here, so
    the run's files and its log.md entry land and are committed as one record
    (knowledge_store.apply_changes).
    """
    now = datetime.now()
    timestamp_slug = now.strftime("%Y%m%d-%H%M%S")
    extracted_by = f"{provider}:{model}"
    if reasoning:
        extracted_by += f":{reasoning}"
    extracted_at = now.replace(microsecond=0).isoformat()

    resolved_base = base_dir.resolve()
    changes = []
    routed = Counter()
    counts = Counter()
    chars = 0
    for c in candidates:
        cid = c.get("id") or ""
        if not CANDIDATE_ID_RE.match(cid):
            print(f"  warn: skipping candidate with unusable id {cid!r}", file=sys.stderr)
            continue
        declared = c.get("scope") or ""
        dest, note, mismatch = route_candidate_scope(declared, scope, truths_root)
        if note:
            # Onto the candidate's own warnings so the note reaches --json-out,
            # and to the log so an unattended run says what moved. That list
            # otherwise holds schema defects, which are counted and printed as
            # "candidate(s) with schema warnings"; a clean re-scope is not a
            # defect, and stays out of that count only because the summary block
            # runs before this function.
            c.setdefault("warnings", []).append(note)
            print(f"  warn: {cid}: {note}", file=sys.stderr)
        out_dir = base_dir / dest
        path = out_dir / f"{cid}--{timestamp_slug}.md"
        # Belt and braces: both segments are model-authored, so the write must
        # land in base_dir/<dest> even if either pattern above is ever loosened.
        resolved_out = out_dir.resolve()
        if path.resolve().parent != resolved_out or resolved_out.parent != resolved_base:
            print(f"  warn: skipping candidate {cid!r}: {path} escapes {base_dir}", file=sys.stderr)
            continue
        raw = override_source_sessions(c["raw"], session_id)
        raw = inject_source_tickets(raw, ticket_ids)
        raw = strip_scope_mismatch(raw)
        fields = {
            "status": "candidate",
            "extracted_at": extracted_at,
            "extracted_by": extracted_by,
        }
        if mismatch:
            # route_candidate_scope's own verdict, not a second derivation of it:
            # re-deriving "was this a mismatch" here would be free to drift.
            fields["scope_mismatch"] = mismatch
        body = inject_frontmatter(raw, fields)
        # Policy enforcement point on the output side: a secret that reached the
        # model some other way — a hand-edited store, a model echo — still never
        # lands in the store. See docs/transcript-trust-and-redaction.md.
        body, found, n = redact_with_report(body)
        counts.update(found)
        chars += n
        changes.append(write_change(path, body))
        routed[dest] += 1
    log_redaction("candidates", counts, chars)
    return changes, routed


def measured_defect(c: dict) -> str:
    """Why a `kind: measured` truth lacks its class's shape, "" when it has it.

    The class is what the sections prove, not what the model calls it: a
    Hypothesis the measurement contradicted, a Measurement a reader can re-run
    and whose numbers it states, and where the finding Applies beyond the
    ticket that produced it.
    """
    missing = [heading for key, heading in MEASURED_SECTIONS if not c.get(key)]
    if missing:
        return f"without {', '.join(missing)}"
    measurement = c["measurement"]
    commands = [block.strip() for block in MEASUREMENT_FENCE_RE.findall(measurement)]
    prose = MEASUREMENT_FENCE_RE.sub(" ", measurement)
    commands += [span for span in MEASUREMENT_INLINE_RE.findall(prose) if len(span.split()) > 1]
    if not any(commands):
        return "whose Measurement has no command"
    results = MEASUREMENT_LIST_MARKER_RE.sub(" ", MEASUREMENT_INLINE_RE.sub(" ", prose))
    if not MEASUREMENT_NUMBER_RE.search(results):
        return "whose Measurement states no number outside its commands"
    return ""


def split_destinations(candidates: list[dict]) -> dict[str, list[dict]]:
    """Group truth-extractor candidates by the destination each one declares.

    A candidate is filed only under a destination it names explicitly and whose
    shape it has — a truth's Claim and How to verify, a ticket's Problem and a
    tk type. Anything else is dropped with a warning: a missing destination is
    never defaulted, because defaulting is the reframe the destination field
    exists to end, and a mis-shaped one would reach a reviewer as something it
    is not. `kind:` is a truth attribute: a truth declaring one is held to that
    kind's shape, and is dropped when the kind is one this process does not
    know (TRUTH_KINDS); any other artifact declaring one is dropped.
    """
    out: dict[str, list[dict]] = {d: [] for d in DESTINATIONS}
    for c in candidates:
        cid = c.get("id") or ""
        dest = c.get("destination") or ""
        if dest not in DESTINATIONS:
            # Model output reaching stderr, which loom ships in transcripts:
            # echoed through the same bound and redaction as a declared scope.
            print(f"  warn: dropping candidate {cid[:80]!r}: destination "
                  f"{echo_scope(dest)!r} is not one of {', '.join(DESTINATIONS)}",
                  file=sys.stderr)
            continue
        if dest == "truth" and not (c.get("claim") and c.get("verify")):
            print(f"  warn: dropping candidate {cid[:80]!r}: destination truth "
                  f"without Claim and How to verify", file=sys.stderr)
            continue
        kind = c.get("kind") or ""
        if kind and dest != "truth":
            print(f"  warn: dropping candidate {cid[:80]!r}: kind "
                  f"{echo_scope(kind)!r} on destination {dest} — kind is a "
                  f"truth attribute", file=sys.stderr)
            continue
        if kind and kind not in TRUTH_KINDS:
            print(f"  warn: dropping candidate {cid[:80]!r}: kind "
                  f"{echo_scope(kind)!r} is not one of {', '.join(TRUTH_KINDS)}",
                  file=sys.stderr)
            continue
        defect = measured_defect(c) if kind == MEASURED_KIND else ""
        if defect:
            print(f"  warn: dropping candidate {cid[:80]!r}: {MEASURED_KIND} truth "
                  f"{defect}", file=sys.stderr)
            continue
        if dest == "ticket" and not (c.get("problem") and c.get("ticket_type") in TICKET_TYPES):
            print(f"  warn: dropping candidate {cid[:80]!r}: destination ticket "
                  f"without a Problem and a ticket_type of {' or '.join(TICKET_TYPES)}",
                  file=sys.stderr)
            continue
        out[dest].append(c)
    return out


def decision_candidates(candidates: list[dict]) -> list[dict]:
    """A decision run's candidates, less any that declare the ticket destination
    or a truth `kind:`.

    parse_truth accepts a ticket-shaped artifact whatever the run, but only a
    truth run routes by destination: a decision run files everything under
    _candidates/decisions/, where a ticket would reach a reviewer as a decision.
    A kind is checked only on a truth, so a decision declaring one would reach a
    reviewer claiming a class nothing vetted.
    """
    out = []
    for c in candidates:
        cid = c.get("id") or ""
        if c.get("destination") == "ticket":
            print(f"  warn: dropping candidate {cid[:80]!r}: destination ticket "
                  f"in a decision run", file=sys.stderr)
            continue
        if c.get("kind"):
            print(f"  warn: dropping candidate {cid[:80]!r}: kind "
                  f"{echo_scope(c['kind'])!r} in a decision run — kind is a "
                  f"truth attribute", file=sys.stderr)
            continue
        out.append(c)
    return out


def append_extract_log(extract_type: str, scope: str, session_id: str, count: int,
                       routed: Counter) -> dict | None:
    """Build the log.md append for one extraction run — one entry per run, in the
    store's `## [YYYY-MM-DD] <summary>` convention.

    Skips silently if log.md doesn't exist — the file is bootstrapped at store
    init, not by the extractor — and returns None, so the run's record carries
    no entry that was never written.
    """
    log_path = KNOWLEDGE_ROOT / "log.md"
    if not log_path.exists():
        return None
    today = date.today().isoformat()
    return append_change(log_path, f"\n## [{today}] {run_label(extract_type, scope, session_id, count, routed)}\n")


def short_session(session_id: str) -> str:
    """The id truncation run_label interpolates, kept out of the f-string so the
    fallback for a session id we could not derive stays legible."""
    return session_id[:8] if session_id else "?"


def run_label(extract_type: str, scope: str, session_id: str, count: int,
              routed: Counter) -> str:
    """One run's label, verbatim in both the log.md entry (after its date) and
    the knowledge-store commit subject — they name the same unit, so an edit
    here moves both rather than desyncing them.

    `routed` is the per-scope count emit_candidates filed; anything under a scope
    other than the requested one is named in the label, because otherwise the
    permanent record says a run filed under one scope when it filed under two."""
    label = f"extract {short_session(session_id)} | {scope} | {count} {extract_type} candidate(s)"
    elsewhere = ", ".join(f"{n} → {s}" for s, n in sorted(routed.items()) if s != scope)
    if elsewhere:
        label += f" ({elsewhere})"
    return label


def keywords(text: str) -> set[str]:
    words = re.findall(r"[a-z][a-z0-9_-]{2,}", text.lower())
    return {w for w in words if w not in STOPWORDS}


def similarity(a: dict, b: dict) -> float:
    # Exact id match short-circuits — this is the same truth.
    if a.get("id") and a["id"] == b.get("id"):
        return 1.0
    score = 0.0
    ta, tb = keywords(a["title"]), keywords(b["title"])
    if ta and tb:
        score += 0.4 * len(ta & tb) / max(len(ta | tb), 1)
    ca, cb = keywords(a["claim"]), keywords(b["claim"])
    if ca and cb:
        score += 0.4 * len(ca & cb) / max(len(ca | cb), 1)
    pa, pb = set(a["evidence_paths"]), set(b["evidence_paths"])
    if pa and pb and (pa & pb):
        score += 0.2
    return min(score, 1.0)


def compare_keyword(candidates: list[dict], refs: list[dict]) -> dict:
    # Build all (ref_idx, cand_idx, score) triples, sort by score desc, then
    # greedy-assign. This is closer to optimal bipartite matching than the
    # naive per-ref greedy, which is order-dependent.
    valid_cands = [(i, c) for i, c in enumerate(candidates) if c.get("valid")]
    triples = []
    for ri, ref in enumerate(refs):
        for ci, cand in valid_cands:
            triples.append((similarity(ref, cand), ri, ci))
    triples.sort(key=lambda t: -t[0])

    ref_match = {}
    used_refs = set()
    used_cands = set()
    for score, ri, ci in triples:
        if ri in used_refs or ci in used_cands:
            continue
        ref_match[ri] = (ci, score)
        used_refs.add(ri)
        used_cands.add(ci)

    results = []
    for ri, ref in enumerate(refs):
        ci, score = ref_match.get(ri, (None, 0.0))
        results.append({
            "ref_id": ref["id"],
            "ref_title": ref["title"],
            "matched_idx": ci,
            "matched_id": candidates[ci]["id"] if ci is not None else None,
            "score": score,
        })
    mean = sum(r["score"] for r in results) / len(results) if results else 0.0
    extras = [i for i, c in enumerate(candidates) if c.get("valid") and i not in used_cands]
    return {"results": results, "mean": mean, "extras": extras}


JUDGE_PROMPT = """You are judging whether a truth extractor recovered a set of reference truths from an input session artifact. Your job: for each reference truth, identify which candidate (if any) describes the SAME underlying fact — even if wording, framing, or emphasis differs.

Two claims are the same truth if they describe the same architectural mechanism, root cause, or operational rule. Two claims are DIFFERENT if they describe different mechanisms, even if they share keywords.

Examples of equivalent framings (should MATCH):
- "Review agents have no tk access; skills must inline ticket content" == "Review skills must inline ticket content into agent prompts, because agents can't fetch it themselves"
- "Pipeline stages depend on (type, risk)" == "Using-forge SKILL.md is wrong about task and chore stages; source pipeline definition is authoritative"

Examples of different framings (should NOT match):
- "Stale dist bundle undeploys src/tk fixes" vs "Spec skill bypasses review gate" — unrelated mechanisms
- "MCP coercion failures cluster" vs "Review agents are stateless" — different subsystems

---

Reference truths:

{REFS}

Candidate truths extracted by the model:

{CANDS}

---

For each reference, output the letter of the best-matching candidate (if any), plus a score:
- 1.0 = same underlying fact, any framing
- 0.7 = strongly related, same general area, partially overlapping claim
- 0.3 = tangentially related
- 0.0 = unrelated or no match

Each candidate may match at most one reference (pick the best pairing).

Output ONLY a JSON object on a single line, no preamble:
{{"1": ["A", 1.0], "2": [null, 0.0], "3": ["C", 0.7], ...}}

Use null when no candidate matches the reference at all.
"""


def compare_llm(candidates: list[dict], refs: list[dict], provider: str, model: str, reasoning: str = "medium") -> dict:
    """Use an LLM to judge semantic equivalence between candidates and references."""
    valid = [c for c in candidates if c.get("valid")]
    if not valid or not refs:
        return {"results": [], "mean": 0.0, "extras": []}

    def fmt_truth(idx, label, t):
        lines = [
            f"{label}. id: {t['id']}",
            f"   title: {t['title']}",
            f"   claim: {t['claim'][:400]}",
        ]
        ev_paths = t.get("evidence_paths", [])
        ev_commits = t.get("evidence_commits", [])
        if ev_paths or ev_commits:
            ev_parts = [f"path:{p}" for p in ev_paths[:3]] + [f"commit:{c}" for c in ev_commits[:2]]
            lines.append(f"   evidence: {', '.join(ev_parts)}")
        else:
            lines.append(f"   evidence: NONE")
        return "\n".join(lines)

    refs_block = "\n\n".join(fmt_truth(i, str(i + 1), r) for i, r in enumerate(refs))
    cands_block = "\n\n".join(
        fmt_truth(i, chr(ord("A") + i), c) for i, c in enumerate(valid)
    )
    prompt = JUDGE_PROMPT.replace("{REFS}", refs_block).replace("{CANDS}", cands_block)

    raw = call_llm(prompt, provider, model, reasoning)
    # Extract JSON object from response (tolerate leading/trailing whitespace/text)
    match = re.search(r"\{[^{}]*\}", raw)
    if not match:
        sys.stderr.write(f"[judge] failed to parse JSON from response:\n{raw}\n")
        return compare_keyword(candidates, refs)
    try:
        parsed = json.loads(match.group(0))
    except json.JSONDecodeError as e:
        sys.stderr.write(f"[judge] json parse error: {e}\nraw: {match.group(0)}\n")
        return compare_keyword(candidates, refs)

    # Map valid-candidate index to its original index in the full candidates list
    valid_to_original = [i for i, c in enumerate(candidates) if c.get("valid")]

    results = []
    used_cands = set()
    for i, ref in enumerate(refs):
        key = str(i + 1)
        entry = parsed.get(key, [None, 0.0])
        if not isinstance(entry, list) or len(entry) != 2:
            entry = [None, 0.0]
        label, score = entry
        matched_idx = None
        matched_id = None
        if label and isinstance(label, str):
            cand_pos = ord(label.upper()) - ord("A")
            if 0 <= cand_pos < len(valid):
                matched_idx = valid_to_original[cand_pos]
                matched_id = candidates[matched_idx]["id"]
                used_cands.add(matched_idx)
        results.append({
            "ref_id": ref["id"],
            "ref_title": ref["title"],
            "matched_idx": matched_idx,
            "matched_id": matched_id,
            "score": float(score) if isinstance(score, (int, float)) else 0.0,
        })

    mean = sum(r["score"] for r in results) / len(results) if results else 0.0
    extras = [i for i, c in enumerate(candidates) if c.get("valid") and i not in used_cands]
    return {"results": results, "mean": mean, "extras": extras}


# Must be an alias the configured codex account accepts: plain gpt-5 and
# gpt-5.4 are rejected with a 400 on ChatGPT-account codex.
DEFAULT_CODEX_MODEL = "gpt-5.6-sol"

PRESETS = {
    "fast": {"provider": "codex", "model": DEFAULT_CODEX_MODEL, "reasoning": "low"},
    "deep": {"provider": "claude", "model": "sonnet", "reasoning": "medium"},
}


def summary_with_provenance(text: str, session_id: str, scope: str,
                            source_runtime: str, ticket_ids: list[str]) -> str:
    # Replace the legacy model-authored metadata section: a second, invented
    # session id would contradict the authoritative source frontmatter.
    text = re.sub(r"(?ms)^### Metadata[^\n]*\n.*?(?=^### |\Z)", "", text)
    provenance = {"session_id": session_id, "project": scope,
                  "source_runtime": source_runtime, "source_tickets": ticket_ids}
    metadata = "\n".join(f"{key}: {json.dumps(value)}" for key, value in provenance.items())
    metadata, counts, chars = redact_with_report(metadata)
    log_redaction("summary provenance", counts, chars)
    return "---\n" + metadata + "\n---\n\n" + text


def summary_provenance(path: Path) -> tuple[str | None, list[str]]:
    """Read optional JSON-valued provenance written by summary_with_provenance.

    Legacy summaries have neither field. Hand-edited metadata has the same
    validation and collection bound as ticket citations read from raw input.
    """
    match = re.match(r"^---\n(.*?)\n---(?:\n|$)", path.read_text(), re.DOTALL)
    fields = {}
    if match:
        for line in match.group(1).splitlines():
            key, _, value = line.partition(":")
            if key not in ("source_runtime", "source_tickets"):
                continue
            try:
                fields[key] = json.loads(value)
            except json.JSONDecodeError:
                print(f"[extract] warning: ignoring malformed summary {key}", file=sys.stderr)
    runtime = fields.get("source_runtime")
    if runtime not in ("claude-code", "cursor-cli", "antigravity-cli"):
        runtime = None
    tickets = fields.get("source_tickets", [])
    if not isinstance(tickets, list):
        print("[extract] warning: ignoring malformed summary source_tickets", file=sys.stderr)
        return runtime, []
    valid = []
    for ticket in tickets:
        if not isinstance(ticket, str) or not TICKET_ID_RE.match(ticket) or redact(ticket) != ticket:
            print("[extract] warning: ignoring invalid summary ticket citation", file=sys.stderr)
            continue
        if ticket not in valid:
            valid.append(ticket)
        if len(valid) >= MAX_SOURCE_TICKETS:
            break
    return runtime, valid


def candidate_record(c: dict) -> dict:
    """One candidate as --json-out reports it. A measured truth carries its
    kind and the sections that make it one, so a run's record shows what was
    measured and not only what was concluded."""
    record = {"id": c["id"], "title": c["title"], "scope": c.get("scope", ""),
              "destination": c.get("destination", ""), "claim": c.get("claim", ""),
              "verify": c.get("verify", ""), "evidence_count": c.get("evidence_count", 0),
              "warnings": c.get("warnings", [])}
    if c.get("destination") == "truth" and c.get("kind") == MEASURED_KIND:
        record["kind"] = c["kind"]
        record.update({key: c.get(key, "") for key, _ in MEASURED_SECTIONS})
    return record


def main():
    p = argparse.ArgumentParser(
        description=__doc__.splitlines()[0],
        epilog=f"Presets: --preset fast ({DEFAULT_CODEX_MODEL} low, default) | --preset deep (sonnet)",
    )
    p.add_argument("--extract-type", default="truth", choices=list(TYPE_CONFIG),
                    help="what to extract: truth or decision (default: truth)")
    p.add_argument("--input", required=True, help="path to session artifact (markdown or jsonl)")
    p.add_argument("--input-format", default="auto", choices=["auto", "summary", "raw"],
                    help="input format: summary (markdown), raw (jsonl), or auto (detect from extension)")
    p.add_argument("--scope", default="forge",
                    help="scope directory under knowledge/truths, or 'auto' to resolve it "
                         "from --project-path via the repo's .loom-project marker")
    p.add_argument("--project-path", default=".", help="path --scope auto resolves from (default: cwd)")
    p.add_argument("--preset", choices=list(PRESETS), help=f"shortcut: fast ({DEFAULT_CODEX_MODEL} low) or deep (sonnet)")
    p.add_argument("--provider", default="codex", choices=["claude", "codex"], help="LLM provider (default: codex)")
    p.add_argument("--model", default=DEFAULT_CODEX_MODEL, help=f"model alias/id (default: {DEFAULT_CODEX_MODEL})")
    p.add_argument("--reasoning", default="low", choices=["low", "medium", "high", "xhigh"], help="codex reasoning effort (default: low)")
    p.add_argument("--threshold", type=float, default=0.5, help="pass threshold for mean score")
    p.add_argument("--dry-run", action="store_true", help="print the full prompt and exit")
    p.add_argument("--show-output", action="store_true", help="print raw model output before parsing")
    p.add_argument("--judge", default="llm", choices=["keyword", "llm"], help="scoring method (default: llm)")
    p.add_argument("--judge-provider", default="claude", choices=["claude", "codex"], help="LLM provider for the judge")
    p.add_argument("--judge-model", default="haiku", help="model for --judge=llm")
    p.add_argument("--judge-reasoning", default="low", choices=["low", "medium", "high", "xhigh"], help="codex reasoning effort for the judge")
    p.add_argument("--json-out", default="", help="write a structured json result to this path")
    p.add_argument("--raw-out", default="", help="write raw model output to this path")
    p.add_argument("--summarize", action="store_true",
                    help="two-stage pipeline for raw input: preprocess → summarize → extract. "
                         "Adds one LLM call but improves extraction quality on raw transcripts.")
    p.add_argument("--summarize-model", default="", help="model for summarization step (defaults to same as --model)")
    p.add_argument("--summarize-provider", default="", help="provider for summarization step (defaults to same as --provider)")
    p.add_argument("--summarize-reasoning", default="", help="reasoning effort for summarization step (defaults to same as --reasoning)")
    p.add_argument("--benchmark", action="store_true",
                    help="score against eval set (truths-eval/) instead of training set (truths/). "
                         "Training refs are still shown as few-shot examples — eval refs are never shown.")
    p.add_argument("--no-emit-candidates", dest="emit_candidates", action="store_false",
                    help="don't write candidate files to ~/.loom/knowledge/_candidates/<type>s/<scope>/. "
                         "Useful for benchmark / debugging runs.")
    p.set_defaults(emit_candidates=True)
    args = p.parse_args()

    # Apply preset overrides (only if user didn't also set the individual flags)
    if args.preset:
        preset = PRESETS[args.preset]
        for k, v in preset.items():
            setattr(args, k, v)

    # --scope auto derives the scope from the project's .loom-project marker, so
    # everything downstream sees a resolved name.
    if args.scope == "auto":
        resolved = resolve_project(args.project_path)
        for warning in resolved.warnings:
            print(f"[extract] scope auto: {warning}", file=sys.stderr)
        if resolved.name is None:
            sys.exit(f"scope auto: cannot resolve a project name for {args.project_path} — pass an explicit --scope")
        print(f"[extract] scope auto: {describe_project(resolved)}", file=sys.stderr)
        args.scope = resolved.name

    input_path = Path(args.input).expanduser()
    if not input_path.exists():
        sys.exit(f"input not found: {input_path}")

    input_format = args.input_format
    if input_format == "auto":
        input_format = "raw" if str(input_path).endswith(".jsonl") else "summary"
    transcript = load_transcript(input_path) if input_format == "raw" else None
    session_id = transcript["session_id"] if transcript else _extract_session_id(input_path)
    source_runtime, ticket_ids = ((transcript["source_runtime"], []) if transcript
                                  else summary_provenance(input_path))

    # Resolve type-specific config (prompt, directories, sentinel)
    tcfg = TYPE_CONFIG[args.extract_type]
    prompt_path = tcfg["prompt"]
    knowledge_root = tcfg["training"]
    eval_root = tcfg["eval"]
    sentinel = tcfg["sentinel"]

    if not prompt_path.exists():
        sys.exit(f"prompt not found: {prompt_path}")

    template = prompt_path.read_text()

    # Training refs: always loaded, injected as few-shot examples in the prompt.
    training_refs = load_reference_truths_from(knowledge_root / args.scope)
    if not training_refs:
        print(f"warning: no training {args.extract_type}s in {knowledge_root/args.scope}", file=sys.stderr)

    # Scoring refs: what we score candidates against.
    # --benchmark: score against eval set (never shown to model), filtered to
    # truths sourced from the same session as the input artifact.
    # default: score against training set (same as examples — legacy mode).
    if args.benchmark:
        eval_dir = eval_root / args.scope
        all_eval_refs = load_reference_truths_from(eval_dir, label="eval refs")
        if not all_eval_refs:
            sys.exit(f"no eval truths in {eval_dir} — cannot benchmark without eval set")

        # Filter eval refs to those sourced from the input's session.
        if session_id:
            scoring_refs = [r for r in all_eval_refs
                           if any(session_id.startswith(sid) or sid.startswith(session_id)
                                  for sid in r.get("source_sessions", []))]
            if not scoring_refs:
                print(f"warning: no eval truths match session {session_id} — scoring against all {len(all_eval_refs)} eval refs", file=sys.stderr)
                scoring_refs = all_eval_refs
        else:
            print(f"warning: could not extract session ID from input — scoring against all {len(all_eval_refs)} eval refs", file=sys.stderr)
            scoring_refs = all_eval_refs

        print(f"[extract] BENCHMARK mode: {len(training_refs)} training examples, {len(scoring_refs)} eval targets (filtered from {len(all_eval_refs)} total)", file=sys.stderr)
    else:
        scoring_refs = training_refs

    # For prompt building, always use training refs as few-shot examples.
    refs = training_refs

    # Raw input derives citations from commits before preprocessing truncates
    # their evidence. Retained summaries carry the previously derived ids.
    if input_format == "raw":
        ticket_ids = extract_ticket_ids(input_path, transcript["records"])
    print(f"[extract] source tickets: {', '.join(ticket_ids) if ticket_ids else 'none found'}", file=sys.stderr)

    # Pre-process raw jsonl into a conversation thread
    if input_format == "raw":
        print(f"[extract] pre-processing raw jsonl...", file=sys.stderr)
        input_text = preprocess_jsonl(str(input_path), records=transcript["records"])
        print(f"[extract] preprocessed: {len(input_text):,} chars", file=sys.stderr)
    else:
        # Policy enforcement point: summary input bypasses preprocess(), so the
        # redaction it would have applied happens here instead. See
        # docs/transcript-trust-and-redaction.md.
        input_text, counts, chars = redact_with_report(input_path.read_text())
        log_redaction("summary input", counts, chars)

    # Two-stage pipeline: summarize the preprocessed transcript before extraction.
    # Only applies to raw input. Summary input is already compressed.
    if args.summarize and input_format == "raw":
        if not SUMMARIZER_PATH.exists():
            sys.exit(f"summarizer prompt not found: {SUMMARIZER_PATH}")
        sum_provider = args.summarize_provider or args.provider
        sum_model = args.summarize_model or args.model
        sum_reasoning = args.summarize_reasoning or args.reasoning
        sum_template = SUMMARIZER_PATH.read_text()
        sum_prompt = sum_template.replace("{INPUT}", fence_input(input_text))
        print(f"[extract] summarizing with {sum_provider}:{sum_model} (reasoning={sum_reasoning})...", file=sys.stderr)
        sum_start = time.time()
        summary_text = call_llm(sum_prompt, sum_provider, sum_model, sum_reasoning)
        sum_secs = time.time() - sum_start
        print(f"[extract] summary: {len(summary_text):,} chars in {sum_secs:.1f}s", file=sys.stderr)

        summary_text = summary_with_provenance(summary_text, session_id, args.scope,
                                               source_runtime, ticket_ids)

        # Save intermediate summary if raw-out path is set
        raw_path = args.raw_out
        if not raw_path and args.json_out:
            raw_path = args.json_out.replace(".json", ".raw.txt")
        if raw_path:
            # Appending when the suffix is absent keeps the summary from landing
            # on raw_path, which the raw output overwrites below.
            if raw_path.endswith(".raw.txt"):
                sum_path = raw_path.removesuffix(".raw.txt") + ".summary.txt"
            else:
                sum_path = raw_path + ".summary.txt"
            Path(sum_path).write_text(summary_text)
            print(f"[extract] intermediate summary saved to {sum_path}", file=sys.stderr)

        # Feed the summary (not the raw transcript) to the truth extractor.
        # Switch input_format to "summary" so the extractor prompt uses summary guidance.
        input_text = summary_text
        input_format = "summary"
    elif args.summarize and input_format != "raw":
        print(f"[extract] --summarize ignored (input is already a summary)", file=sys.stderr)

    today = date.today().isoformat()
    prompt = build_prompt(template, refs, input_text, today, input_format, session_id)

    if args.dry_run:
        print(prompt)
        return

    print(f"[extract] type: {args.extract_type}", file=sys.stderr)
    print(f"[extract] input: {input_path} ({input_format})", file=sys.stderr)
    print(f"[extract] scope: {args.scope}", file=sys.stderr)
    print(f"[extract] provider: {args.provider}", file=sys.stderr)
    print(f"[extract] model: {args.model}", file=sys.stderr)
    if args.provider == "codex":
        print(f"[extract] reasoning: {args.reasoning}", file=sys.stderr)
    print(f"[extract] refs loaded: {len(refs)}", file=sys.stderr)
    print(f"[extract] prompt size: {len(prompt)} chars", file=sys.stderr)
    print(f"[extract] calling {args.provider} CLI...", file=sys.stderr)

    extract_start = time.time()
    output = call_llm(prompt, args.provider, args.model, args.reasoning)
    extract_secs = time.time() - extract_start

    print(f"[extract] response: {len(output)} chars in {extract_secs:.1f}s", file=sys.stderr)

    # Save raw output if requested (or auto-derive path from json-out)
    raw_path = args.raw_out
    if not raw_path and args.json_out:
        raw_path = args.json_out.replace(".json", ".raw.txt")
    if raw_path:
        Path(raw_path).write_text(output)
        print(f"[extract] raw output saved to {raw_path}", file=sys.stderr)

    if args.show_output:
        print("\n---RAW OUTPUT---", file=sys.stderr)
        print(output, file=sys.stderr)
        print("---END RAW OUTPUT---\n", file=sys.stderr)

    candidates = parse_output(output, sentinel)
    valid = [c for c in candidates if c.get("valid")]
    invalid = [c for c in candidates if not c.get("valid")]
    # A truth run files each candidate under the destination it declares, and
    # drops one that declares none; a decision run has the one destination its
    # type names, and drops a ticket that has no route there.
    if args.extract_type == "truth":
        by_destination = split_destinations(valid)
    else:
        by_destination = {args.extract_type: decision_candidates(valid)}
    routable = [c for group in by_destination.values() for c in group]
    dropped = len(valid) - len(routable)
    valid = routable
    print(f"[extract] parsed {len(valid)} valid / {len(invalid)} invalid candidate(s)"
          + (f", {dropped} dropped for their destination" if dropped else ""))

    warned = 0
    for c in valid:
        title = c["title"][:70] or "<no title>"
        ev = c.get("evidence_count", 0)
        ev_tag = f" [ev:{ev}]" if ev else " [NO-EVIDENCE]"
        dest_tag = " [ticket]" if c.get("destination") == "ticket" else ""
        print(f"  + {c['id'] or '<no id>':50} {title}{ev_tag}{dest_tag}")
        if c.get("warnings"):
            warned += 1
            for w in c["warnings"]:
                print(f"    warn: {w}")
    for c in invalid:
        err = c.get("error", "missing required sections/fields")
        print(f"  ! <invalid>                                          {err}")
    if warned:
        print(f"  ({warned} candidate(s) with schema warnings)")

    # Persist candidates to the knowledge store unless explicitly disabled
    # or running in benchmark mode (a measurement run, not production).
    if args.emit_candidates and not args.benchmark:
        reasoning = args.reasoning if args.provider == "codex" else None
        for destination, group in by_destination.items():
            if not group:
                continue
            # Resolved here rather than at import, so the tree follows the
            # store this run writes.
            base = (KNOWLEDGE_ROOT / "_candidates" / "tickets" if destination == "ticket"
                    else tcfg["candidates"])
            # truths/, not the type's own tree, for every destination — the gate
            # the sweep applies (scopeInStore) and the only directory `loom
            # knowledge scope add` creates, so gating a decision run on
            # decisions/<scope>/ would refuse every scope onboarded before it
            # filed a decision, and a ticket run on a tree nothing onboards.
            changes, routed = emit_candidates(group, base, args.scope,
                                              args.provider, args.model, reasoning, session_id,
                                              ticket_ids, TYPE_CONFIG["truth"]["training"])
            # One write per destination, covering its candidate files and the
            # log.md append together, committed as one record by the store
            # rather than here — so each record reads as `N <destination>
            # candidate(s)` in the log's existing convention. A destination
            # that produced no candidate to write records nothing at all — not
            # even a zero-count log.md entry, which would be an entry no commit
            # of this run's could carry.
            if not changes:
                continue
            count = len(changes)
            log_change = append_extract_log(destination, args.scope,
                                            session_id, count, routed)
            if log_change:
                changes.append(log_change)
            message = run_label(destination, args.scope, session_id, count, routed)
            try:
                reason = apply_changes(message, changes)
            except StoreWriteError as exc:
                # Fatal: the run produced candidates and the store did not get
                # them, and writing them anywhere else is what the single entry
                # point exists to prevent.
                sys.exit(f"[extract] knowledge store write failed: {exc}")
            # Per scope, not per run: a run that re-scoped a candidate wrote to
            # more than one directory, and naming only --scope would be wrong.
            destinations = ", ".join(f"{base}/{s}/ ({n})"
                                     for s, n in sorted(routed.items()))
            print(f"[extract] wrote {count} candidate(s) → {destinations}", file=sys.stderr)
            if reason:
                print(f"[extract] knowledge store not committed: {reason}", file=sys.stderr)
            else:
                # loom flattens and bounds the subject it records, so a pathological
                # scope or session id reads here as it was, not as it was recorded.
                print(f"[extract] committed to knowledge store: {message}", file=sys.stderr)

    # Only truth-destined candidates are scored: the references are truths, and
    # a ticket candidate matching one would be credited for a claim it was
    # never meant to make.
    scored = [c for c in valid if c.get("destination") != "ticket"]

    if not scoring_refs:
        print("\n[extract] no scoring refs to compare against — skipping scoring")
        if args.json_out:
            Path(args.json_out).write_text(json.dumps({
                "input": str(input_path),
                "session_id": session_id,
                "source_runtime": source_runtime,
                "source_tickets": ticket_ids,
                "scope": args.scope,
                "provider": args.provider,
                "model": args.model,
                "reasoning": args.reasoning if args.provider == "codex" else None,
                "extract_secs": extract_secs,
                "candidates_valid": len(valid),
                "candidates_invalid": len(invalid),
                "ticket_candidates": len(by_destination.get("ticket", [])),
                "references_loaded": 0,
                "verdict": "UNSCORED",
                "candidates": [candidate_record(c) for c in valid],
            }, indent=2))
        return

    judge_start = time.time()
    if args.judge == "llm":
        print(f"[extract] judging with {args.judge_provider}:{args.judge_model}...", file=sys.stderr)
        report = compare_llm(scored, scoring_refs, args.judge_provider, args.judge_model, args.judge_reasoning)
    else:
        report = compare_keyword(scored, scoring_refs)
    judge_secs = time.time() - judge_start
    print()
    print(f"== Coverage vs reference ({args.judge} scoring) ==")
    for r in report["results"]:
        status = "HIT " if r["score"] >= args.threshold else "MISS"
        match = r["matched_id"] or "<no match>"
        print(f"  {status}  score={r['score']:.2f}  {r['ref_id']}")
        print(f"         matched: {match}")

    if report["extras"]:
        print(f"\n  Extra candidates not in reference: {len(report['extras'])}")
        for i in report["extras"]:
            print(f"    + {scored[i]['id']}")

    print()
    print(f"Mean score: {report['mean']:.2f}")
    print(f"Threshold:  {args.threshold}")
    verdict = "PASS" if report["mean"] >= args.threshold else "FAIL"
    print(f"Verdict:    {verdict}")
    print(f"Timing:     extract {extract_secs:.1f}s + judge {judge_secs:.1f}s")

    if args.json_out:
        Path(args.json_out).write_text(json.dumps({
            "input": str(input_path),
            "session_id": session_id,
            "source_runtime": source_runtime,
            "source_tickets": ticket_ids,
            "scope": args.scope,
            "provider": args.provider,
            "model": args.model,
            "reasoning": args.reasoning if args.provider == "codex" else None,
            "extract_secs": extract_secs,
            "judge_secs": judge_secs,
            "candidates_valid": len(valid),
            "candidates_invalid": len(invalid),
            "ticket_candidates": len(by_destination.get("ticket", [])),
            "benchmark": args.benchmark,
            "training_refs": len(training_refs),
            "references_loaded": len(scoring_refs),
            "reference_hits": sum(1 for r in report["results"] if r["score"] >= args.threshold),
            "mean_score": report["mean"],
            "verdict": verdict,
            "references": report["results"],
            "extras": [scored[i]["id"] for i in report["extras"]],
            "candidates": [candidate_record(c) for c in valid],
        }, indent=2))

    sys.exit(0 if verdict == "PASS" else 1)


if __name__ == "__main__":
    main()
