"""agy transcripts reach the model only through preprocess() and its redaction."""
import json
import tempfile
import unittest
from pathlib import Path

from preprocess import preprocess
from transcript import load_transcript

ROOT = Path(__file__).resolve().parent.parent
FIXTURE = ROOT / "internal/parse/agyparse/testdata/transcript_full.jsonl"
SESSION = "13d0d4b4-bea8-4ac8-b6e3-b8617d9a879e"
# Fake, shaped to redact.py's anthropic-key pattern.
SECRET = "sk-ant-api03-" + "aB3" * 20


class AgyPreprocessTest(unittest.TestCase):
    def setUp(self):
        tmp = tempfile.TemporaryDirectory()
        self.addCleanup(tmp.cleanup)
        self.root = Path(tmp.name)

    def planted(self, *, error=False):
        """The retained fixture with SECRET in the user's request and in the
        read_file result, named as the receiver names a received session."""
        steps = [json.loads(line) for line in FIXTURE.read_text().splitlines()]
        steps[0]["content"] = steps[0]["content"].replace(
            "</USER_REQUEST>", f"My key is {SECRET}\n</USER_REQUEST>")
        steps[2]["content"] += "\n2: api_key: " + SECRET
        if error:
            steps[2]["status"] = "ERROR"
            steps[2]["error"] = "denied " + SECRET
        path = self.root / f"{SESSION}.jsonl"
        path.write_text("".join(json.dumps(s) + "\n" for s in steps))
        return path

    def test_fixture_reads_as_agy(self):
        path = self.root / f"{SESSION}.jsonl"
        path.write_bytes(FIXTURE.read_bytes())
        transcript = load_transcript(path)
        self.assertEqual(transcript["session_id"], SESSION)
        self.assertEqual(transcript["source_runtime"], "antigravity-cli")
        thread = preprocess(str(path), records=transcript["records"])
        self.assertIn("USER: Read the file hello.txt", thread)
        self.assertNotIn("ADDITIONAL_METADATA", thread)
        self.assertIn("TOOL: read_file(Path=__WORKSPACE__/hello.txt)", thread)
        self.assertIn("1: fixture-word: heron", thread)
        self.assertIn("ASSISTANT:\nheron", thread)

    def test_planted_secret_is_redacted(self):
        for error in (False, True):
            with self.subTest(error=error):
                path = self.planted(error=error)
                thread = preprocess(str(path))
                self.assertNotIn(SECRET, thread)
                self.assertNotIn(SECRET[:24], thread)
                self.assertEqual(thread.count("[REDACTED:anthropic-key]"), 2)
                self.assertIn("USER: Read the file hello.txt", thread)
                self.assertIn("ERROR:" if error else "RESULT:", thread)

    def test_shell_calls_read_as_bash(self):
        steps = [
            {"step_index": 0, "type": "USER_INPUT", "content": "<USER_REQUEST>\ncommit\n</USER_REQUEST>"},
            {"step_index": 1, "type": "PLANNER_RESPONSE", "model": "gemini-4-neon-low",
             "tool_calls": [{"name": "run_command", "args": {"CommandLine": "git commit -m x", "WaitMsBeforeAsync": 5000}}]},
            {"step_index": 2, "type": "GENERIC", "status": "DONE", "content": "[main abc1234] [loom/agy-0001] Do it"},
        ]
        path = self.root / f"{SESSION}.jsonl"
        path.write_text("".join(json.dumps(s) + "\n" for s in steps))
        thread = preprocess(str(path))
        self.assertIn("TOOL: Bash(git commit -m x)", thread)
        self.assertIn("[main abc1234] [loom/agy-0001] Do it", thread)


if __name__ == "__main__":
    unittest.main()
