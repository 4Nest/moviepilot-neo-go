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
_HEADING_RE = re.compile(r"^(#{1,6})\s+(.*)$")
_SKIP_SECTION_KEYWORDS = ("docker 镜像", "镜像更新", "镜像地址", "docker image", "镜像拉取")
_WRAPPER_HEADING_KEYWORDS = ("重点更新", "更新日志", "更新内容", "changelog", "what's changed")
_PINNED_SECTION_KEYWORDS = ("核心亮点", "版本亮点", "highlights", "breaking", "升级提示", "升级顺序", "重要提示")


def _text_length(text: str) -> int:
    """按 Telegram UTF-16 code units 计算文本长度。"""
    return len(text.encode("utf-16-le")) // 2


def _clean_markdown_line(text: str) -> str:
    """将 Markdown 列表项中的链接与成对加粗标记清洗为干净文本，保留行内反引号代码片段。"""
    cleaned = _MD_LINK_RE.sub(r"\1", text.strip())
    cleaned = _MD_BOLD_RE.sub(r"\1", cleaned)
    return cleaned.strip()


def _is_wrapper_heading(title: str) -> bool:
    """识别纯外层包装标题（如版本号大标题、'重点更新'），避免渲染为空分节。"""
    low = title.strip().lower()
    if any(kw in low for kw in _WRAPPER_HEADING_KEYWORDS):
        return True
    if low.startswith("moviepilot") or re.fullmatch(r"v?\d+\.\d+\.\d+(?:[-+][\w.]+)?", low):
        return True
    return False


def _is_pinned_section(title: str) -> bool:
    """识别需要始终置顶默认展开的亮点或升级提示章节。"""
    low = title.strip().lower()
    return any(kw in low for kw in _PINNED_SECTION_KEYWORDS)


def _parse_release_sections(notes: str) -> list[tuple[str, list[str]]]:
    """解析 Release Notes 为按章节分组的结构 `[(section_title, [items...])]`，跳过 Docker 镜像块。"""
    sections: list[tuple[str, list[str]]] = []
    cur_title = ""
    cur_bullets: list[str] = []
    cur_paras: list[str] = []
    in_code_fence = False
    skip_section = False

    def flush() -> None:
        nonlocal cur_bullets, cur_paras
        picked = cur_bullets if cur_bullets else cur_paras
        if picked:
            if sections and sections[-1][0] == cur_title:
                sections[-1][1].extend(picked)
            else:
                sections.append((cur_title, list(picked)))
        cur_bullets = []
        cur_paras = []

    for raw_line in notes.splitlines():
        stripped = raw_line.strip()
        if stripped.startswith("```"):
            in_code_fence = not in_code_fence
            continue
        if in_code_fence or not stripped:
            continue

        heading_match = _HEADING_RE.match(stripped)
        if heading_match:
            flush()
            heading_text = _clean_markdown_line(heading_match.group(2))
            low = heading_text.lower()
            skip_section = any(keyword in low for keyword in _SKIP_SECTION_KEYWORDS)
            if skip_section or _is_wrapper_heading(heading_text):
                cur_title = ""
            else:
                cur_title = heading_text
            continue

        if skip_section or stripped in {"---", "***", "___"}:
            continue

        if stripped.startswith("- ") or stripped.startswith("* "):
            item = _clean_markdown_line(stripped[2:])
            if item:
                cur_bullets.append(item)
        else:
            item = _clean_markdown_line(stripped)
            if item:
                cur_paras.append(item)

    flush()
    if not sections:
        raise ValueError("发布说明不能为空，请至少提供一条有效更新内容")
    return sections


def _parse_release_lines(notes: str) -> list[str]:
    """解析 Release Notes 为扁平条目列表（兼容旧调用方）。"""
    return [item for _, items in _parse_release_sections(notes) for item in items]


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


def _render_rich_sections_html(sections: list[tuple[str, list[str]]], truncated: bool = False) -> str:
    """将分节变更列表渲染为结构化 HTML（保留小节标题与列表层级）。"""
    blocks: list[str] = []
    has_named = any(title for title, _ in sections)
    for idx, (title, items) in enumerate(sections):
        if not items:
            continue
        li_html = [_format_rich_note_item(item) for item in items]
        if truncated and idx == len(sections) - 1:
            li_html.append("<li>…更多改动请查看完整更新日志。</li>")
        ul_html = f"<ul>{''.join(li_html)}</ul>"
        if title:
            blocks.append(f"<p><b>{_format_rich_inline(title)}</b></p>\n{ul_html}")
        elif has_named:
            blocks.append(f"<p><b>其他更新</b></p>\n{ul_html}")
        else:
            blocks.append(ul_html)
    if truncated and not blocks:
        blocks.append("<ul><li>…更多改动请查看完整更新日志。</li></ul>")
    return "\n".join(blocks)


def _render_rich_html(
    version: str,
    selected_sections: list[tuple[str, list[str]]],
    total_count: int,
    collapsed: bool,
    repository_url: str,
    docker_hub_image: str,
    ghcr_image: str,
    truncated: bool = False,
) -> str:
    """组装符合 Telegram Bot API 10.1+ 规范的正式版 Rich HTML 卡片（支持核心亮点直展 + 分节明细清晰排版）。"""
    escaped_version = html.escape(version, quote=True)
    release_url = f"{repository_url}/releases/tag/{quote(version, safe='')}"
    docker_hub_url = f"https://hub.docker.com/r/{docker_hub_image}"
    docker_hub_pull = f"docker pull {docker_hub_image}:latest"
    ghcr_pull = f"docker pull {ghcr_image}:latest"

    pinned_sections = [(t, items) for t, items in selected_sections if t and _is_pinned_section(t) and items]
    detail_sections = [(t, items) for t, items in selected_sections if not (t and _is_pinned_section(t)) and items]

    parts: list[str] = []
    if pinned_sections:
        parts.append(_render_rich_sections_html(pinned_sections, truncated=truncated and not detail_sections))
        if detail_sections:
            detail_count = sum(len(items) for _, items in detail_sections)
            named_detail_count = sum(1 for t, _ in detail_sections if t)
            detail_html = _render_rich_sections_html(detail_sections, truncated=truncated)
            if collapsed:
                summary_label = (
                    f"📋 完整更新清单（{named_detail_count} 个模块 · 共 {detail_count} 项）"
                    if named_detail_count >= 2
                    else f"📋 完整更新清单（共 {detail_count} 项）"
                )
                parts.append(f"<details><summary>{summary_label}</summary>{detail_html}</details>")
            else:
                parts.append(detail_html)
    else:
        body_html = _render_rich_sections_html(selected_sections, truncated=truncated)
        if collapsed:
            parts.append(
                f"<details><summary>✨ 更新内容（共 {total_count} 项）</summary>{body_html}</details>"
            )
        else:
            has_named = any(title for title, _ in selected_sections)
            if has_named:
                parts.append(body_html)
            else:
                parts.append(f"<p><b>✨ 更新内容</b></p>\n{body_html}")

    notes_section = "\n".join(parts)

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


def _trim_sections_to_count(sections: list[tuple[str, list[str]]], limit: int) -> list[tuple[str, list[str]]]:
    """按条目上限依次保留各分节前缀。"""
    out: list[tuple[str, list[str]]] = []
    remain = limit
    for title, items in sections:
        if remain <= 0:
            break
        take = items[:remain]
        if take:
            out.append((title, take))
            remain -= len(take)
    return out


def build_rich_release_payload(
    version: str,
    notes: str,
    repository: str,
    channel: str = RELEASE_CHANNEL,
    docker_hub_image: str = DOCKER_HUB_IMAGE,
    ghcr_image: str = GHCR_IMAGE,
) -> dict[str, Any]:
    """生成 Telegram Bot API 10.1+ `sendRichMessage` 正式版公告载荷，超长自动按条裁剪不截断文本。"""
    sections = _parse_release_sections(notes)
    all_items = [item for _, items in sections for item in items]
    repository_url = f"https://github.com/{quote(repository, safe='/')}"
    if _text_length(version) > 128:
        raise ValueError("版本号过长")

    plain_body_len = _text_length("\n\n".join(all_items))
    collapsed = len(all_items) > COLLAPSE_AFTER_ITEMS or plain_body_len > COLLAPSE_AFTER_LENGTH

    rich_html = _render_rich_html(
        version=version,
        selected_sections=sections,
        total_count=len(all_items),
        collapsed=collapsed,
        repository_url=repository_url,
        docker_hub_image=docker_hub_image,
        ghcr_image=ghcr_image,
        truncated=False,
    )
    if len(rich_html) > RICH_SAFE_HTML_LENGTH:
        kept_count = 0
        for count in range(1, len(all_items) + 1):
            candidate = _render_rich_html(
                version=version,
                selected_sections=_trim_sections_to_count(sections, count),
                total_count=len(all_items),
                collapsed=True,
                repository_url=repository_url,
                docker_hub_image=docker_hub_image,
                ghcr_image=ghcr_image,
                truncated=True,
            )
            if len(candidate) > RICH_SAFE_HTML_LENGTH:
                break
            kept_count = count
        rich_html = _render_rich_html(
            version=version,
            selected_sections=_trim_sections_to_count(sections, kept_count),
            total_count=len(all_items),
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


def _format_legacy_line_html(item: str) -> str:
    """格式化经典 HTML 单条要点（加粗中文冒号主题前缀并安全转义）。"""
    sep_index = item.find("：")
    if 0 < sep_index <= 64:
        topic = html.escape(item[:sep_index])
        detail = html.escape(item[sep_index + 1:])
        return f"• <b>{topic}</b>：{detail}"
    return f"• {html.escape(item)}"


def _render_legacy_sections(
    sections: list[tuple[str, list[str]]],
    truncated: bool = False,
) -> tuple[str, str]:
    """同时生成经典 HTML 所需的 (plain_text, html_text)，保留分节层级与安全转义。"""
    plain_blocks: list[str] = []
    html_blocks: list[str] = []
    has_named = any(title for title, _ in sections)
    for idx, (title, items) in enumerate(sections):
        if not items:
            continue
        p_lines: list[str] = []
        h_lines: list[str] = []
        if title:
            p_lines.append(f"▸ {title}")
            h_lines.append(f"<b>▸ {html.escape(title)}</b>")
        elif has_named:
            p_lines.append("▸ 其他更新")
            h_lines.append("<b>▸ 其他更新</b>")
        for item in items:
            p_lines.append(f"• {item}")
            h_lines.append(_format_legacy_line_html(item))
        if truncated and idx == len(sections) - 1:
            p_lines.append("…更多改动请查看完整更新日志。")
            h_lines.append("…更多改动请查看完整更新日志。")
        plain_blocks.append("\n".join(p_lines))
        html_blocks.append("\n".join(h_lines))
    if truncated and not plain_blocks:
        plain_blocks.append("…更多改动请查看完整更新日志。")
        html_blocks.append("…更多改动请查看完整更新日志。")
    return "\n\n".join(plain_blocks), "\n\n".join(html_blocks)


def build_release_payload(
    version: str,
    notes: str,
    repository: str,
    channel: str = RELEASE_CHANNEL,
    docker_hub_image: str = DOCKER_HUB_IMAGE,
    ghcr_image: str = GHCR_IMAGE,
) -> dict[str, Any]:
    """生成经典 `sendMessage`（HTML）公告载荷，用于向下兼容自动降级；保留分节结构并安全裁剪。"""
    sections = _parse_release_sections(notes)
    all_items = [item for _, items in sections for item in items]
    image_tag = version
    header = f"🎬 MoviePilot-Neo-Go {version}\n正式版发布\n\n✨ 更新内容"
    footer = (
        f"\n\n🐳 镜像更新\n"
        f"docker pull {docker_hub_image}:latest\n"
        f"docker pull {ghcr_image}:latest\n\n"
        f"🏷 标签 latest · {image_tag} · {SUPPORTED_PLATFORMS_LABEL}"
    )

    selected_sections = sections
    truncated = False
    plain_body, html_body = _render_legacy_sections(selected_sections, truncated=False)
    if _text_length(header + "\n" + plain_body + footer) > MAX_MESSAGE_LENGTH:
        kept_count = 0
        for count in range(1, len(all_items) + 1):
            cand_plain, _ = _render_legacy_sections(_trim_sections_to_count(sections, count), truncated=True)
            if _text_length(header + "\n" + cand_plain + footer) > MAX_MESSAGE_LENGTH:
                break
            kept_count = count
        selected_sections = _trim_sections_to_count(sections, kept_count)
        truncated = True
        plain_body, html_body = _render_legacy_sections(selected_sections, truncated=True)

    if _text_length(header + "\n" + plain_body + footer) > MAX_MESSAGE_LENGTH:
        raise ValueError("版本号过长")

    pinned_sections = [(t, items) for t, items in selected_sections if t and _is_pinned_section(t) and items]
    detail_sections = [(t, items) for t, items in selected_sections if not (t and _is_pinned_section(t)) and items]
    should_collapse = len(all_items) > COLLAPSE_AFTER_ITEMS or _text_length(plain_body) > COLLAPSE_AFTER_LENGTH

    if pinned_sections and detail_sections and should_collapse:
        _, pinned_html = _render_legacy_sections(pinned_sections, truncated=False)
        _, detail_html = _render_legacy_sections(detail_sections, truncated=truncated)
        formatted_body = f"{pinned_html}\n\n<blockquote expandable>{detail_html}</blockquote>"
    elif should_collapse:
        formatted_body = f"<blockquote expandable>{html_body}</blockquote>"
    else:
        formatted_body = html_body

    has_pinned_heading = bool(pinned_sections)
    notes_title_line = "" if has_pinned_heading else "<b>✨ 更新内容</b>\n"
    text = (
        f"🎬 <b>MoviePilot-Neo-Go</b> <code>{html.escape(version)}</code>\n"
        f"<b>正式版发布</b>\n\n"
        f"{notes_title_line}{formatted_body}\n\n"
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
