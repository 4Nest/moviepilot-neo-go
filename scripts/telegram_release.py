"""生成 MoviePilot-Neo-Go 正式版 Telegram 公告（优先 Rich Message，附经典 HTML 自动降级）并校验发送结果。

本模块仅负责构建请求载荷与校验响应，不直接持有或读取机器人凭证；网络请求由 GitHub Actions 工作流执行。
"""

import argparse
import html
import json
import re
import sys
from pathlib import Path
from typing import Any, Optional
from urllib.parse import quote


RELEASE_CHANNEL = "@MoviePilot_NEO"
DOCKER_HUB_IMAGE = "4nest/moviepilot-neo-go"
GHCR_IMAGE = "ghcr.io/4nest/moviepilot-neo-go"
SUPPORTED_PLATFORMS_LABEL = "amd64 · arm64"
SUPPORTED_PLATFORMS_FULL = "linux/amd64 & linux/arm64"

MAX_MESSAGE_LENGTH = 4096
RICH_MAX_HTML_LENGTH = 32768
RICH_SAFE_HTML_LENGTH = 30000
COLLAPSE_AFTER_ITEMS = 6
COLLAPSE_AFTER_LENGTH = 1200

_INLINE_CODE_RE = re.compile(r"`([^`\n]+)`")
_MD_LINK_RE = re.compile(r"\[([^\]]+)\]\((https?://[^)\s]+)\)")
_MD_BOLD_RE = re.compile(r"\*\*([^*\n]+)\*\*")
_HEADING_RE = re.compile(r"^#{1,6}\s+(.*)$")
_SKIP_SECTION_KEYWORDS = ("docker 镜像", "镜像更新", "镜像地址", "docker image")


def _text_length(text: str) -> int:
    """按 Telegram UTF-16 code units 计算文本长度。"""
    return len(text.encode("utf-16-le")) // 2


def _clean_markdown_line(text: str) -> str:
    """将 Markdown 列表项中的链接与成对加粗标记清洗为干净文本，保留行内反引号代码片段。"""
    cleaned = _MD_LINK_RE.sub(r"\1", text.strip())
    cleaned = _MD_BOLD_RE.sub(r"\1", cleaned)
    return cleaned.strip()


def _parse_release_lines(notes: str) -> list[str]:
    """解析 Release Notes，同时兼容纯 `- ` 列表与带标题/代码块的 GitHub Release Markdown。"""
    bullet_items: list[str] = []
    paragraph_items: list[str] = []
    in_code_fence = False
    skip_section = False

    for raw_line in notes.splitlines():
        stripped = raw_line.strip()
        if stripped.startswith("```"):
            in_code_fence = not in_code_fence
            continue
        if in_code_fence or not stripped:
            continue

        heading_match = _HEADING_RE.match(stripped)
        if heading_match:
            heading_text = heading_match.group(1).strip().lower()
            skip_section = any(keyword in heading_text for keyword in _SKIP_SECTION_KEYWORDS)
            continue

        if skip_section or stripped in {"---", "***", "___"}:
            continue

        if stripped.startswith("- ") or stripped.startswith("* "):
            item = _clean_markdown_line(stripped[2:])
            if item:
                bullet_items.append(item)
        else:
            item = _clean_markdown_line(stripped)
            if item:
                paragraph_items.append(item)

    items = bullet_items if bullet_items else paragraph_items
    if not items:
        raise ValueError("发布说明不能为空，请至少提供一条有效更新内容")
    return items


def _format_rich_inline(text: str) -> str:
    """安全转义 Rich HTML 文本，并将行内反引号片段转为 `<code>`（禁止原始 HTML 注入）。"""
    escaped = html.escape(text, quote=True)
    return _INLINE_CODE_RE.sub(lambda match: f"<code>{match.group(1)}</code>", escaped)


def _format_rich_note_item(item: str) -> str:
    """将单条更新说明格式化为 `<li>`，若含中文冒号主题前缀则加粗主题词提升扫读层次。"""
    sep_index = item.find("：")
    if 0 < sep_index <= 64:
        topic = item[:sep_index]
        detail = item[sep_index + 1:]
        return f"<li><b>{_format_rich_inline(topic)}</b>：{_format_rich_inline(detail)}</li>"
    return f"<li>{_format_rich_inline(item)}</li>"


def _render_rich_html(
    version: str,
    selected_items: list[str],
    total_count: int,
    collapsed: bool,
    repository_url: str,
    docker_hub_image: str,
    ghcr_image: str,
    truncated: bool = False,
) -> str:
    """组装符合 Telegram Bot API 10.1+ 规范的正式版 Rich HTML 卡片。"""
    escaped_version = html.escape(version, quote=True)
    release_url = f"{repository_url}/releases/tag/{quote(version, safe='')}"
    docker_hub_url = f"https://hub.docker.com/r/{docker_hub_image}"
    docker_hub_pull = f"docker pull {docker_hub_image}:latest"
    ghcr_pull = f"docker pull {ghcr_image}:latest"

    list_items = [_format_rich_note_item(item) for item in selected_items]
    if truncated:
        list_items.append("<li>…更多改动请查看完整更新日志。</li>")
    notes_list_html = f"<ul>{''.join(list_items)}</ul>"

    if collapsed:
        notes_section = (
            f"<details><summary>✨ 更新内容（共 {total_count} 项）</summary>"
            f"{notes_list_html}</details>"
        )
    else:
        notes_section = f"<p><b>✨ 更新内容</b></p>\n{notes_list_html}"

    meta_table = (
        "<table bordered striped compact>"
        f"<tr><td>🏷 版本</td><td><b><code>{escaped_version}</code></b></td>"
        "<td>📦 渠道</td><td><b><code>latest</code></b></td></tr>"
        f"<tr><td>🖥 架构</td><td><code>{SUPPORTED_PLATFORMS_LABEL}</code></td>"
        "<td>🐳 仓库</td><td>Docker Hub · GHCR</td></tr>"
        "</table>"
    )

    pull_block = (
        "<p><b>🐳 镜像更新</b></p>\n"
        f"<pre>{html.escape(docker_hub_pull, quote=True)}\n"
        f"{html.escape(ghcr_pull, quote=True)}</pre>"
    )

    button_rows = (
        "<tg-button-row>"
        f'<tg-button type="copy_text" text="{html.escape(docker_hub_pull, quote=True)}">📋 复制 Docker Hub</tg-button>'
        f'<tg-button type="copy_text" text="{html.escape(ghcr_pull, quote=True)}">📋 复制 GHCR</tg-button>'
        "</tg-button-row>\n"
        "<tg-button-row>"
        f'<tg-button type="url" style="primary" url="{html.escape(release_url, quote=True)}">📄 完整更新日志</tg-button>'
        f'<tg-button type="url" url="{html.escape(docker_hub_url, quote=True)}">🐳 Docker Hub</tg-button>'
        f'<tg-button type="url" url="{html.escape(repository_url, quote=True)}">🏠 项目主页</tg-button>'
        "</tg-button-row>"
    )

    footer = (
        f"<footer>MoviePilot-Neo-Go · latest · {escaped_version} · "
        f"{html.escape(SUPPORTED_PLATFORMS_FULL, quote=True)}</footer>"
    )

    return (
        f"<p><b>🎬 MoviePilot-Neo-Go</b> <code>{escaped_version}</code> · <mark>正式版发布</mark></p>\n"
        f"{meta_table}\n"
        "<hr/>\n"
        f"{notes_section}\n"
        "<hr/>\n"
        f"{pull_block}\n"
        f"{button_rows}\n"
        f"{footer}"
    )


def build_rich_release_payload(
    version: str,
    notes: str,
    repository: str,
    channel: str = RELEASE_CHANNEL,
    docker_hub_image: str = DOCKER_HUB_IMAGE,
    ghcr_image: str = GHCR_IMAGE,
) -> dict[str, Any]:
    """生成 Telegram Bot API 10.1+ `sendRichMessage` 正式版公告载荷，超长自动按条裁剪不截断文本。"""
    items = _parse_release_lines(notes)
    repository_url = f"https://github.com/{quote(repository, safe='/')}"
    if _text_length(version) > 128:
        raise ValueError("版本号过长")

    plain_body_len = _text_length("\n\n".join(items))
    collapsed = len(items) > COLLAPSE_AFTER_ITEMS or plain_body_len > COLLAPSE_AFTER_LENGTH

    rich_html = _render_rich_html(
        version=version,
        selected_items=items,
        total_count=len(items),
        collapsed=collapsed,
        repository_url=repository_url,
        docker_hub_image=docker_hub_image,
        ghcr_image=ghcr_image,
        truncated=False,
    )
    if len(rich_html) > RICH_SAFE_HTML_LENGTH:
        selected: list[str] = []
        for item in items:
            candidate = _render_rich_html(
                version=version,
                selected_items=[*selected, item],
                total_count=len(items),
                collapsed=True,
                repository_url=repository_url,
                docker_hub_image=docker_hub_image,
                ghcr_image=ghcr_image,
                truncated=True,
            )
            if len(candidate) > RICH_SAFE_HTML_LENGTH:
                break
            selected.append(item)
        rich_html = _render_rich_html(
            version=version,
            selected_items=selected,
            total_count=len(items),
            collapsed=True,
            repository_url=repository_url,
            docker_hub_image=docker_hub_image,
            ghcr_image=ghcr_image,
            truncated=True,
        )
        if len(rich_html) > RICH_MAX_HTML_LENGTH:
            raise ValueError("版本号过长")

    return {
        "chat_id": channel,
        "rich_message": {
            "html": rich_html,
        },
    }


def build_release_payload(
    version: str,
    notes: str,
    repository: str,
    channel: str = RELEASE_CHANNEL,
    docker_hub_image: str = DOCKER_HUB_IMAGE,
    ghcr_image: str = GHCR_IMAGE,
) -> dict[str, Any]:
    """生成经典 `sendMessage`（HTML）公告载荷，用于向下兼容自动降级；安全保留改动文本与完整条目。"""
    items = _parse_release_lines(notes)
    entries = [f"• {item}" for item in items]
    image_tag = version
    header = f"🎬 MoviePilot-Neo-Go {version}\n正式版发布"
    footer = (
        f"\n\n🐳 镜像更新\n"
        f"docker pull {docker_hub_image}:latest\n"
        f"docker pull {ghcr_image}:latest\n\n"
        f"🏷 标签 latest · {image_tag} · {SUPPORTED_PLATFORMS_LABEL}"
    )
    summary = "…更多改动请查看完整更新日志。"
    selected = entries
    # Telegram 限制的是解析格式后的文本长度，不能将 HTML 标签或转义字符重复计数。
    if _text_length(header + "\n\n" + "\n\n".join(entries) + footer) > MAX_MESSAGE_LENGTH:
        selected = []
        for entry in entries:
            candidate = header + "\n\n" + "\n\n".join([*selected, entry, summary]) + footer
            if _text_length(candidate) > MAX_MESSAGE_LENGTH:
                break
            selected.append(entry)
        selected.append(summary)
    body = "\n\n".join(selected)
    if _text_length(header + "\n\n" + body + footer) > MAX_MESSAGE_LENGTH:
        raise ValueError("版本号过长")
    formatted_body = html.escape(body)
    if len(selected) > COLLAPSE_AFTER_ITEMS or _text_length(body) > COLLAPSE_AFTER_LENGTH:
        formatted_body = f"<blockquote expandable>{formatted_body}</blockquote>"
    text = (
        f"🎬 <b>MoviePilot-Neo-Go</b> <code>{html.escape(version)}</code>\n"
        f"<b>正式版发布</b>\n\n"
        f"<b>✨ 更新内容</b>\n{formatted_body}\n\n"
        f"<b>🐳 镜像更新</b>\n"
        f"<code>docker pull {html.escape(docker_hub_image)}:latest</code>\n"
        f"<code>docker pull {html.escape(ghcr_image)}:latest</code>\n\n"
        f"<b>🏷 标签</b> <code>latest</code> · <code>{html.escape(image_tag)}</code> · {SUPPORTED_PLATFORMS_LABEL}"
    )
    repository_url = f"https://github.com/{quote(repository, safe='/')}"
    return {
        "chat_id": channel,
        "text": text,
        "parse_mode": "HTML",
        "link_preview_options": {"is_disabled": True},
        "reply_markup": {
            "inline_keyboard": [[
                {"text": "📄 完整更新日志", "url": f"{repository_url}/releases/tag/{quote(version, safe='')}"},
                {"text": "🐳 Docker Hub", "url": f"https://hub.docker.com/r/{docker_hub_image}"},
                {"text": "🏠 项目主页", "url": repository_url},
            ]],
        },
    }


def validate_telegram_response(response: Any, channel: str = RELEASE_CHANNEL) -> int:
    """确认 Telegram 已向目标频道发送消息，拒绝把 HTTP 成功误当作发送成功。"""
    if not isinstance(response, dict) or response.get("ok") is not True:
        raise ValueError("Telegram 发送失败，请检查机器人 Token、频道发文权限和 API 限制")
    result = response.get("result")
    if not isinstance(result, dict) or type(result.get("message_id")) is not int or result["message_id"] <= 0:
        raise ValueError("Telegram 未返回有效的消息编号")
    chat = result.get("chat")
    if not isinstance(chat, dict) or chat.get("type") != "channel":
        raise ValueError("Telegram 返回的目标频道类型不匹配")
    expected_username = channel[1:] if channel.startswith("@") else channel
    if str(chat.get("username", "")).casefold() != expected_username.casefold():
        raise ValueError("Telegram 返回的目标频道不匹配")
    return result["message_id"]


def should_fallback_to_legacy(response: Any) -> bool:
    """仅当服务端明确返回业务拒绝（ok=false 且非 401/403/429）时允许降级经典 HTML；超时绝不重发。"""
    if not isinstance(response, dict) or response.get("ok") is not False:
        return False
    error_code = response.get("error_code")
    if error_code in {401, 403, 429}:
        return False
    return True


def build_custom_channel_payloads(
    post: Any,
    channel: str = RELEASE_CHANNEL,
) -> tuple[dict[str, Any], dict[str, Any]]:
    """根据仓库内专题公告 JSON 构造 Rich Message 与经典 HTML 自动降级双载荷。"""
    if not isinstance(post, dict):
        raise ValueError("专题公告 JSON 根节点必须为对象")
    rich_html = str(post.get("rich_html") or "").strip()
    legacy_html = str(post.get("legacy_html") or "").strip()
    if not rich_html:
        raise ValueError("专题公告缺少 rich_html 内容")
    if not legacy_html:
        raise ValueError("专题公告缺少 legacy_html 内容")
    if len(rich_html) > RICH_MAX_HTML_LENGTH:
        raise ValueError(f"rich_html 长度超出 {RICH_MAX_HTML_LENGTH} 字符上限")
    plain_legacy = html.unescape(re.sub(r"<[^>]+>", "", legacy_html))
    if _text_length(plain_legacy) > MAX_MESSAGE_LENGTH:
        raise ValueError(f"legacy_html 纯文本长度超出 {MAX_MESSAGE_LENGTH} UTF-16 单元上限")

    rich_payload: dict[str, Any] = {
        "chat_id": channel,
        "rich_message": {
            "html": rich_html,
        },
    }
    legacy_payload: dict[str, Any] = {
        "chat_id": channel,
        "text": legacy_html,
        "parse_mode": "HTML",
        "link_preview_options": {"is_disabled": True},
    }
    inline_keyboard = post.get("inline_keyboard")
    if isinstance(inline_keyboard, list) and inline_keyboard:
        legacy_payload["reply_markup"] = {"inline_keyboard": inline_keyboard}
    return rich_payload, legacy_payload


def main(argv: Optional[list[str]] = None) -> int:
    """生成发送载荷或验证 API 响应，执行过程不读取机器人凭证。"""
    parser = argparse.ArgumentParser(description="MoviePilot-Neo-Go 正式版 Telegram 发布公告")
    commands = parser.add_subparsers(dest="command", required=True)

    prepare = commands.add_parser("prepare")
    prepare.add_argument("--version", required=True)
    prepare.add_argument("--repository", required=True)
    prepare.add_argument("--notes-file", type=Path, required=True)
    prepare.add_argument("--output", type=Path, required=True)
    prepare.add_argument("--rich-output", type=Path, required=False, default=None)
    prepare.add_argument("--channel", default=RELEASE_CHANNEL)
    prepare.add_argument("--docker-hub-image", default=DOCKER_HUB_IMAGE)
    prepare.add_argument("--ghcr-image", default=GHCR_IMAGE)

    prepare_custom = commands.add_parser("prepare-custom")
    prepare_custom.add_argument("--post-file", type=Path, required=True)
    prepare_custom.add_argument("--output", type=Path, required=True)
    prepare_custom.add_argument("--rich-output", type=Path, required=False, default=None)
    prepare_custom.add_argument("--channel", default=RELEASE_CHANNEL)

    check = commands.add_parser("check")
    check.add_argument("--response-file", type=Path, required=True)
    check.add_argument("--mode", choices=("rich", "legacy"), default="legacy")
    check.add_argument("--channel", default=RELEASE_CHANNEL)

    fallback = commands.add_parser("should-fallback")
    fallback.add_argument("--response-file", type=Path, required=True)

    args = parser.parse_args(argv)
    try:
        if args.command == "prepare":
            notes_text = args.notes_file.read_text(encoding="utf-8")
            payload = build_release_payload(
                args.version,
                notes_text,
                args.repository,
                channel=args.channel,
                docker_hub_image=args.docker_hub_image,
                ghcr_image=args.ghcr_image,
            )
            args.output.write_text(json.dumps(payload, ensure_ascii=False), encoding="utf-8")
            if args.rich_output is not None:
                rich_payload = build_rich_release_payload(
                    args.version,
                    notes_text,
                    args.repository,
                    channel=args.channel,
                    docker_hub_image=args.docker_hub_image,
                    ghcr_image=args.ghcr_image,
                )
                args.rich_output.write_text(json.dumps(rich_payload, ensure_ascii=False), encoding="utf-8")
        elif args.command == "prepare-custom":
            post_data = json.loads(args.post_file.read_text(encoding="utf-8"))
            rich_payload, legacy_payload = build_custom_channel_payloads(post_data, channel=args.channel)
            args.output.write_text(json.dumps(legacy_payload, ensure_ascii=False), encoding="utf-8")
            if args.rich_output is not None:
                args.rich_output.write_text(json.dumps(rich_payload, ensure_ascii=False), encoding="utf-8")
        elif args.command == "should-fallback":
            response = json.loads(args.response_file.read_text(encoding="utf-8"))
            if should_fallback_to_legacy(response):
                desc = str(response.get("description") or "未知原因")
                code = response.get("error_code")
                print(
                    f"sendRichMessage 被服务端拒绝（code={code}：{desc}），准备降级至经典 HTML 公告。",
                    file=sys.stderr,
                )
                return 0
            return 1
        else:
            response = json.loads(args.response_file.read_text(encoding="utf-8"))
            message_id = validate_telegram_response(response, channel=args.channel)
            suffix = "（Rich Message）" if args.mode == "rich" else ""
            channel_slug = args.channel[1:] if args.channel.startswith("@") else args.channel
            print(f"正式版公告已发送{suffix}：https://t.me/{channel_slug}/{message_id}")
    except (OSError, ValueError) as error:
        if args.command == "should-fallback":
            return 1
        print(f"Telegram 公告处理失败：{error}", file=sys.stderr)
        return 1
    return 0


if __name__ == "__main__":
    sys.exit(main())
