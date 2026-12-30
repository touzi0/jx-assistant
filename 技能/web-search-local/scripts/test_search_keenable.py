
import importlib.util
import io
import os
import sys
import unittest
from contextlib import redirect_stdout
from unittest import mock

HERE = os.path.dirname(os.path.abspath(__file__))
SCRIPT = os.path.join(HERE, "search.py")
spec = importlib.util.spec_from_file_location("jx_search", SCRIPT)
search = importlib.util.module_from_spec(spec)
spec.loader.exec_module(search)

ENV_KEYS = ("JX_SEARCH_ZHIPU_KEY", "JX_SEARCH_BOCHA_KEY", "JX_SEARCH_KEENABLE_KEY")


class KeenableSearchTest(unittest.TestCase):
    def setUp(self):
        self.saved = {k: os.environ.pop(k, None) for k in ENV_KEYS}

    def tearDown(self):
        for k, v in self.saved.items():
            if v is None:
                os.environ.pop(k, None)
            else:
                os.environ[k] = v

    def run_main(self, responses):
        calls = []

        def fake_post(url, payload, headers=None):
            calls.append((url, payload, headers or {}))
            value = responses[url]
            if isinstance(value, Exception):
                raise value
            return value

        out = io.StringIO()
        with mock.patch.object(search, "post_json", fake_post), \
                mock.patch.object(sys, "argv", ["search.py", "--query", "go modules", "--count", "3"]), \
                redirect_stdout(out):
            code = search.main()
        return code, calls, out.getvalue()

    def test_without_key_keenable_is_not_called(self):
        code, calls, _ = self.run_main({
            search.FIRECRAWL_URL: {"data": {"web": [{"title": "F", "url": "https://example.com/f", "description": "d"}]}},
        })
        self.assertEqual(code, 0)
        self.assertEqual([c[0] for c in calls], [search.FIRECRAWL_URL])

    def test_key_uses_keenable_before_firecrawl_and_maps_snippet(self):
        os.environ["JX_SEARCH_KEENABLE_KEY"] = "keen-test"
        code, calls, out = self.run_main({
            search.KEENABLE_URL: {"results": [{"title": "Go modules", "url": "https://example.com/go", "snippet": "Module snippet"}]},
        })
        self.assertEqual(code, 0)
        self.assertEqual(len(calls), 1)
        url, payload, headers = calls[0]
        self.assertEqual(url, "https://api.keenable.ai/v1/search")
        self.assertEqual(headers.get("X-API-Key"), "keen-test")
        self.assertEqual(payload, {"query": "go modules", "max_results": 3})
        self.assertIn("Module snippet", out)
        self.assertIn("keenable", out)

    def test_configured_key_engines_still_go_first(self):
        os.environ["JX_SEARCH_KEENABLE_KEY"] = "keen-test"
        os.environ["JX_SEARCH_BOCHA_KEY"] = "bocha-test"
        code, calls, _ = self.run_main({
            search.BOCHA_URL: {"data": {"webPages": {"value": [{"name": "B", "url": "https://example.com/b", "summary": "s"}]}}},
        })
        self.assertEqual(code, 0)
        self.assertEqual([c[0] for c in calls], [search.BOCHA_URL])

    def test_keenable_failure_falls_back_to_firecrawl(self):
        os.environ["JX_SEARCH_KEENABLE_KEY"] = "keen-test"
        code, calls, _ = self.run_main({
            search.KEENABLE_URL: OSError("down"),
            search.FIRECRAWL_URL: {"data": {"web": [{"title": "F", "url": "https://example.com/f", "description": "d"}]}},
        })
        self.assertEqual(code, 0)
        self.assertEqual([c[0] for c in calls], [search.KEENABLE_URL, search.FIRECRAWL_URL])


if __name__ == "__main__":
    unittest.main()
