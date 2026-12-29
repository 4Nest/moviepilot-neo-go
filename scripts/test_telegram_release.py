"""MoviePilot-Neo-Go 正式版 Telegram 公告脚本单元测试（纯标准库，不连接外网）。"""

import json
import tempfile
import unittest
from pathlib import Path

from scripts.telegram_release import (
    DOCKER_HUB_IMAGE,
    GHCR_IMAGE,
    RELEASE_CHANNEL,
    RICH_MAX_HTML_LENGTH,
    build_custom_channel_payloads,
    build_release_payload,
    build_rich_release_payload,
    main,
    should_fallback_to_legacy,
    validate_telegram_response,
)


class TelegramReleaseTests(unittest.TestCase):
    def test_parses_github_release_markdown_and_skips_docker_section(self) -> None:
        notes = (
            "## MoviePilot-Neo-Go v1.0.1\n\n"
            "### 修复与文档更新\n"
            "- **修复内置官方插件版本兼容**：将 `min_core_version` 对齐至 `1.0.0`。\n"
            "- **补齐完整文档**：新增 [`README.md`](https://github.com/4Nest/moviepilot-neo-go/blob/main/README.md) 与脚本。\n\n"
            "### Docker 镜像（`linux/amd64` / `linux/arm64`）\n"
            "```bash\n"
            "docker pull ghcr.io/4nest/moviepilot-neo-go:v1.0.1\n"
            "```\n"
        )
        rich = build_rich_release_payload("v1.0.1", notes, "4Nest/moviepilot-neo-go")
        self.assertEqual(rich["chat_id"], RELEASE_CHANNEL)
        rich_html = rich["rich_message"]["html"]
        self.assertIn("MoviePilot-Neo-Go", rich_html)
        self.assertIn("<b>修复内置官方插件版本兼容</b>", rich_html)
        self.assertIn("<code>min_core_version</code>", rich_html)
        self.assertIn("新增 <code>README.md</code> 与脚本。", rich_html)
        self.assertNotIn("https://github.com/4Nest/moviepilot-neo-go/blob/main/README.md", rich_html)
        self.assertIn(f"docker pull {DOCKER_HUB_IMAGE}:latest", rich_html)
        self.assertIn(f"docker pull {GHCR_IMAGE}:latest", rich_html)
        self.assertIn("https://hub.docker.com/r/4nest/moviepilot-neo-go", rich_html)

    def test_escapes_html_and_preserves_legacy_layout(self) -> None:
        notes = '- 修复 <CHS>、A&B 识别。\n- 支持 `latest` 镜像。\n'
        payload = build_release_payload("v1.0.1", notes, "4Nest/moviepilot-neo-go")
        self.assertEqual(payload["chat_id"], "@MoviePilot_NEO")
        self.assertEqual(payload["parse_mode"], "HTML")
        self.assertIn("&lt;CHS&gt;", payload["text"])
        self.assertIn("A&amp;B", payload["text"])
        self.assertNotIn("<CHS>", payload["text"])
        self.assertIn(f"<code>docker pull {DOCKER_HUB_IMAGE}:latest</code>", payload["text"])
        self.assertIn(f"<code>docker pull {GHCR_IMAGE}:latest</code>", payload["text"])
        self.assertEqual(
            payload["reply_markup"]["inline_keyboard"][0][1]["url"],
            "https://hub.docker.com/r/4nest/moviepilot-neo-go",
        )

    def test_collapses_and_truncates_oversized_rich_payload(self) -> None:
        notes = "\n".join(f"- 第 {i} 项：{'修复细节' * 200}" for i in range(1, 60))
        rich = build_rich_release_payload("v1.0.1", notes, "4Nest/moviepilot-neo-go")
        rich_html = rich["rich_message"]["html"]
        self.assertIn("<details><summary>✨ 更新内容（共 59 项）</summary>", rich_html)
        self.assertIn("…更多改动请查看完整更新日志。", rich_html)
        self.assertLessEqual(len(rich_html), RICH_MAX_HTML_LENGTH)

    def test_fallback_policy_and_response_validation(self) -> None:
        self.assertTrue(should_fallback_to_legacy({"ok": False, "error_code": 400, "description": "Bad Request"}))
        self.assertTrue(should_fallback_to_legacy({"ok": False, "error_code": 404, "description": "Not Found"}))
        self.assertFalse(should_fallback_to_legacy({"ok": False, "error_code": 401}))
        self.assertFalse(should_fallback_to_legacy({"ok": False, "error_code": 403}))
        self.assertFalse(should_fallback_to_legacy({"ok": False, "error_code": 429}))
        self.assertFalse(should_fallback_to_legacy({"ok": True}))

        msg_id = validate_telegram_response(
            {"ok": True, "result": {"message_id": 42, "chat": {"type": "channel", "username": "MoviePilot_NEO"}}}
        )
        self.assertEqual(msg_id, 42)
        with self.assertRaises(ValueError):
            validate_telegram_response(
                {"ok": True, "result": {"message_id": 42, "chat": {"type": "channel", "username": "Other"}}}
            )

    def test_cli_prepare_and_check_roundtrip(self) -> None:
        with tempfile.TemporaryDirectory() as tmpdir:
            tmp = Path(tmpdir)
            notes_file = tmp / "notes.md"
            legacy_out = tmp / "legacy.json"
            rich_out = tmp / "rich.json"
            resp_file = tmp / "resp.json"
            notes_file.write_text("- 稳定版本：一切正常。\n", encoding="utf-8")

            rc = main([
                "prepare",
                "--version", "v1.0.1",
                "--repository", "4Nest/moviepilot-neo-go",
                "--notes-file", str(notes_file),
                "--output", str(legacy_out),
                "--rich-output", str(rich_out),
            ])
            self.assertEqual(rc, 0)
            self.assertIn("rich_message", json.loads(rich_out.read_text(encoding="utf-8")))
            self.assertIn("text", json.loads(legacy_out.read_text(encoding="utf-8")))

            resp_file.write_text(
                json.dumps({"ok": True, "result": {"message_id": 7, "chat": {"type": "channel", "username": "MoviePilot_NEO"}}}),
                encoding="utf-8",
            )
            self.assertEqual(main(["check", "--mode", "rich", "--response-file", str(resp_file)]), 0)

    def test_cli_prepare_custom_and_tslm_guide_valid(self) -> None:
        guide_path = Path(__file__).resolve().parent.parent / "docs" / "announcements" / "tslm-v2-guide.json"
        self.assertTrue(guide_path.is_file(), f"缺少 TSLM 专题推文文件: {guide_path}")
        raw = json.loads(guide_path.read_text(encoding="utf-8"))
        rich_payload, legacy_payload = build_custom_channel_payloads(raw)
        self.assertEqual(rich_payload["chat_id"], RELEASE_CHANNEL)
        self.assertIn("ghcr.io/4nest/tslm-v2:latest", rich_payload["rich_message"]["html"])
        self.assertNotIn("<blockquote", rich_payload["rich_message"]["html"])
        self.assertEqual(legacy_payload["parse_mode"], "HTML")

        with tempfile.TemporaryDirectory() as tmpdir:
            tmp = Path(tmpdir)
            legacy_out = tmp / "custom-legacy.json"
            rich_out = tmp / "custom-rich.json"
            rc = main([
                "prepare-custom",
                "--post-file", str(guide_path),
                "--output", str(legacy_out),
                "--rich-output", str(rich_out),
            ])
            self.assertEqual(rc, 0)
            self.assertIn("rich_message", json.loads(rich_out.read_text(encoding="utf-8")))
            self.assertIn("text", json.loads(legacy_out.read_text(encoding="utf-8")))

    def test_pinned_highlights_stay_expanded_with_grouped_details(self) -> None:
        notes = (
            "## ✨ 核心亮点\n"
            "- **原生接入光鸭云盘**：扫码授权、MD5/GCID 秒传与 302 直链全栈贯通\n"
            "- **115 Cookie 全链路操作**：支持 Cookie 通道上传、秒传、重命名与移动\n\n"
            "## ☁️ 云盘与 STRM\n"
            "- **多云通用限速**：目录与直链 QPS 同步热生效\n"
            "- **光鸭目录缓存修复**：按路径浏览不再串写根目录缓存\n\n"
            "## 🔎 站点、识别与订阅\n"
            "- **站点熔断升级**：支持阶梯退避与 `/etc/hosts` 热切\n"
            "- **大词表试跑修复**：改走 POST 请求体彻底消除 414\n"
            "- **观众站适配**：支持新版卡片式站内信与评论正文补抓\n"
        )
        rich = build_rich_release_payload("v1.0.17", notes, "4Nest/moviepilot-neo-go")
        rich_html = rich["rich_message"]["html"]
        self.assertIn("<p><b>✨ 核心亮点</b></p>", rich_html)
        self.assertIn("<details><summary>📋 完整更新清单（2 个模块 · 共 5 项）</summary>", rich_html)
        self.assertIn("<p><b>☁️ 云盘与 STRM</b></p>", rich_html)
        self.assertIn("<p><b>🔎 站点、识别与订阅</b></p>", rich_html)
        # 核心亮点必须位于 details 折叠块之前（始终默认展开可见）
        self.assertLess(rich_html.index("✨ 核心亮点"), rich_html.index("<details>"))

        legacy = build_release_payload("v1.0.17", notes, "4Nest/moviepilot-neo-go")
        legacy_text = legacy["text"]
        self.assertIn("<b>▸ ✨ 核心亮点</b>", legacy_text)
        self.assertIn("<blockquote expandable>", legacy_text)
        self.assertLess(legacy_text.index("✨ 核心亮点"), legacy_text.index("<blockquote expandable>"))


if __name__ == "__main__":
    unittest.main()
