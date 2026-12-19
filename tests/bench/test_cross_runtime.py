"""The history probe needs a successful original read in the right conversation."""
import json
import unittest

from io import BytesIO
from urllib.error import HTTPError

from daemon import APIError
from cross_runtime import failure, verified_lookup


class LookupTests(unittest.TestCase):
    def test_failure_is_redacted(self):
        for detail, expected in [("secret text", None), (["secret"], None),
                                 ("incomplete or invalid summary, runtime unchanged", "invalid_summary")]:
            response = BytesIO(json.dumps(dict(message=detail)).encode())
            error = APIError("/sessions/secret/runtime", HTTPError("", 409, "", {}, response))
            result = failure(error, "switch_to_codex")
            self.assertNotIn("secret", json.dumps(result))
            self.assertEqual(result["status"], 409)
            self.assertEqual(result.get("reason"), expected)

    def test_lookup_evidence(self):
        def trace(name="read_session", session="main", error=False, text="code", call_id="a"):
            return [dict(tool_call=dict(id="a", name=name, arguments=json.dumps(dict(session_id=session)))),
                    dict(tool_result=dict(tool_call_id=call_id, is_error=error, text=text))]

        def check(parts):
            return verified_lookup(parts, "main", "code")

        self.assertTrue(check(trace()))
        self.assertTrue(check(trace(name="zotigo_read_session")))
        self.assertFalse(check([]))
        self.assertFalse(check(trace(error=True)))
        self.assertFalse(check(trace(session="other")))
        self.assertFalse(check(trace(text="answer missing")))
        self.assertFalse(check(trace(call_id="unrelated")))
        self.assertFalse(check(trace() + trace(name="send_session_message")))


if __name__ == "__main__":
    unittest.main()
