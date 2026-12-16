"""
番茄小说网 (Fanqie Novel) 自动章节上传服务
=========================================

使用 Playwright 进行浏览器自动化，支持：
1. Cookie 认证（用户从浏览器复制 Cookie）
2. 作品列表获取
3. 单章 / 批量章节上传
4. 上传状态追踪

作者后台地址: https://fanqienovel.com/writer/home
"""

import asyncio
from contextlib import asynccontextmanager
import json
import logging
import os
import re
import time as _time
from typing import Annotated, Optional
from urllib.parse import parse_qs, urlparse
from uuid import UUID

import httpx
from fastapi import APIRouter, HTTPException
from pydantic import BaseModel, ConfigDict, Field, model_validator

from runtime_capabilities import deployment_feature_enabled

router = APIRouter(prefix="/fanqie", tags=["fanqie"])
logger = logging.getLogger("fanqie")

# ── 常量 ──────────────────────────────────────────────────────────────────────
FANQIE_BASE = "https://fanqienovel.com"
WRITER_HOME = f"{FANQIE_BASE}/writer/home"
WRITER_LOGIN = f"{FANQIE_BASE}/writer/login"

# Playwright 浏览器实例（延迟初始化）
_playwright = None
_browser = None
_browser_engine = ""
_camoufox_manager = None
_browser_lock = asyncio.Lock()
_book_upload_locks: dict[str, tuple[asyncio.Lock, int]] = {}
_book_upload_locks_guard = asyncio.Lock()

_FANQIE_PUBLIC_ERROR_DETAILS = frozenset({
    "Cookie 字符串为空或格式错误",
    "Cookie 不能为空",
    "Cookie 已过期",
    "Cookie 已过期，请重新登录获取",
    "找不到新建章节按钮",
    "找不到可用的章节正文编辑器",
    "章节正文未正确写入编辑器",
    "找不到保存或发布按钮",
    "浏览器自动化暂时不可用",
    "浏览器自动化依赖未安装",
    "Camoufox 浏览器不可用",
    "FANQIE_BROWSER_ENGINE 配置无效",
})

# ── 请求模型 ──────────────────────────────────────────────────────────────────

class StrictRequest(BaseModel):
    model_config = ConfigDict(extra="forbid", str_strip_whitespace=True)


CookieString = Annotated[str, Field(min_length=3, max_length=65536)]
BookID = Annotated[str, Field(pattern=r"^\d{1,40}$")]
ChapterTitle = Annotated[str, Field(min_length=1, max_length=500)]
ChapterContent = Annotated[str, Field(min_length=1, max_length=5_000_000)]


class CookiesRequest(StrictRequest):
    project_id: UUID
    cookies: CookieString


class UploadRequest(StrictRequest):
    project_id: UUID
    book_id: BookID
    title: ChapterTitle
    content: ChapterContent
    chapter_id: Optional[UUID] = None


class UploadWithCookiesRequest(UploadRequest):
    cookies: CookieString


class BatchChapterRequest(StrictRequest):
    chapter_id: UUID
    title: ChapterTitle
    content: ChapterContent


class BatchUploadRequest(StrictRequest):
    project_id: UUID
    cookies: CookieString
    book_id: BookID
    chapters: list[BatchChapterRequest] = Field(min_length=1, max_length=200)

    @model_validator(mode="after")
    def reject_duplicate_chapters(self):
        chapter_ids = [chapter.chapter_id for chapter in self.chapters]
        if len(chapter_ids) != len(set(chapter_ids)):
            raise ValueError("chapters must not contain duplicate chapter_id values")
        return self


class LoginScreenshotRequest(StrictRequest):
    project_id: UUID


# ── 工具函数 ──────────────────────────────────────────────────────────────────

def _parse_cookies(raw: str) -> list[dict]:
    """将原始 cookie 字符串解析为 Playwright 格式的 cookie 列表。"""
    cookies = []
    for pair in raw.split(";"):
        pair = pair.strip()
        if "=" not in pair:
            continue
        name, value = pair.split("=", 1)
        name = name.strip()
        value = value.strip()
        if not name:
            continue
        cookies.append({
            "name": name,
            "value": value,
            "domain": ".fanqienovel.com",
            "path": "/",
        })
    return cookies


def _extract_fanqie_chapter_id(url: str, book_id: str) -> str:
    """Extract a stable remote chapter id without mistaking the book id for it."""
    try:
        parsed = urlparse(url)
    except ValueError:
        return ""
    for key in ("chapter_id", "chapterId", "item_id", "itemId"):
        for value in parse_qs(parsed.query).get(key, []):
            candidate = value.strip()
            if re.fullmatch(r"\d{1,40}", candidate) and candidate != book_id:
                return candidate
    patterns = (
        r"/chapter/(\d{1,40})(?:/|$)",
        r"/chapters/(\d{1,40})(?:/|$)",
        r"/writer/book/\d{1,40}/(?:edit|chapter|chapters)/(\d{1,40})(?:/|$)",
    )
    for pattern in patterns:
        match = re.search(pattern, parsed.path)
        if match and match.group(1) != book_id:
            return match.group(1)
    return ""


def _public_page_url(url: str) -> str:
    """Keep diagnostics useful without returning query fragments or tokens."""
    try:
        parsed = urlparse(url)
    except ValueError:
        return ""
    return parsed._replace(query="", fragment="").geturl()


def _public_fanqie_error(detail: object, fallback: str) -> str:
    """Return only allow-listed browser failures to API consumers.

    Playwright exceptions often echo request headers, storage state, or the
    current page URL. Those details are neither actionable to a writer nor safe
    to persist in an upload record, so unrecognized exception text is replaced
    by a stable operation-specific message.
    """
    candidate = str(detail or "").strip()
    if candidate in _FANQIE_PUBLIC_ERROR_DETAILS:
        return candidate
    return fallback


@asynccontextmanager
async def _book_upload_lock(book_id: str):
    """Serialize publication to one remote book without retaining stale locks."""
    # A Fanqie book is a platform-global remote resource. Two local projects may
    # accidentally target the same book, so project_id must not split this lock.
    key = str(book_id).strip()
    async with _book_upload_locks_guard:
        lock, users = _book_upload_locks.get(key, (asyncio.Lock(), 0))
        _book_upload_locks[key] = (lock, users + 1)
    try:
        async with lock:
            yield
    finally:
        async with _book_upload_locks_guard:
            current = _book_upload_locks.get(key)
            if current is not None and current[0] is lock:
                remaining = current[1] - 1
                if remaining <= 0:
                    _book_upload_locks.pop(key, None)
                else:
                    _book_upload_locks[key] = (lock, remaining)


async def _ensure_browser():
    """确保反检测浏览器已启动；默认严格使用 Camoufox。"""
    if not deployment_feature_enabled("browser"):
        raise HTTPException(
            503,
            "浏览器自动化仅包含在重型 (heavy) 和完整 (complete) 架构中",
        )
    global _playwright, _browser, _browser_engine, _camoufox_manager
    if _browser is not None and _browser.is_connected():
        return _browser

    async with _browser_lock:
        if _browser is not None and _browser.is_connected():
            return _browser

        # A disconnected browser or interrupted startup must not leave its
        # manager/runtime attached to the next request.
        if any((_browser, _playwright, _camoufox_manager, _browser_engine)):
            await _shutdown_browser_locked()

        engine = os.getenv("FANQIE_BROWSER_ENGINE", "camoufox").strip().lower() or "camoufox"
        if engine not in {"camoufox", "auto", "chromium"}:
            raise HTTPException(500, "FANQIE_BROWSER_ENGINE 配置无效")
        if engine in {"camoufox", "auto"}:
            try:
                from camoufox.async_api import AsyncCamoufox

                _camoufox_manager = AsyncCamoufox(
                    headless=True,
                    locale="zh-CN",
                    os=["windows", "macos"],
                    block_webrtc=True,
                    humanize=True,
                )
                _browser = await _camoufox_manager.__aenter__()
                _browser_engine = "camoufox"
                logger.info("Fanqie browser started with Camoufox")
                return _browser
            except Exception as exc:
                await _shutdown_browser_locked()
                if engine == "camoufox":
                    logger.error("Camoufox startup failed: %s", type(exc).__name__)
                    raise HTTPException(503, "Camoufox 浏览器不可用") from exc
                logger.warning(
                    "Camoufox unavailable, falling back to Playwright Chromium: %s",
                    type(exc).__name__,
                )

        try:
            from playwright.async_api import async_playwright
        except ImportError:
            raise HTTPException(
                503,
                "浏览器自动化依赖未安装",
            )

        try:
            _playwright = await async_playwright().start()
            _browser = await _playwright.chromium.launch(
                headless=True,
                args=[
                    "--no-sandbox",
                    "--disable-dev-shm-usage",
                    "--disable-blink-features=AutomationControlled",
                    "--force-webrtc-ip-handling-policy=disable_non_proxied_udp",
                    "--disable-features=IsolateOrigins,site-per-process",
                ],
            )
        except Exception as exc:
            await _shutdown_browser_locked()
            logger.error("Fanqie Chromium startup failed: %s", type(exc).__name__)
            raise HTTPException(503, "浏览器自动化暂时不可用") from exc
        _browser_engine = "chromium"
        return _browser


async def _shutdown_browser_locked():
    """Detach and close browser resources while the caller holds _browser_lock."""
    global _playwright, _browser, _browser_engine, _camoufox_manager
    browser = _browser
    playwright = _playwright
    manager = _camoufox_manager
    engine = _browser_engine
    _browser = None
    _playwright = None
    _camoufox_manager = None
    _browser_engine = ""

    manager_closed = False
    if manager is not None:
        try:
            await manager.__aexit__(None, None, None)
            manager_closed = True
        except Exception as exc:
            logger.warning("Fanqie Camoufox shutdown failed: %s", type(exc).__name__)
    if browser is not None and (manager is None or not manager_closed):
        try:
            await browser.close()
        except Exception as exc:
            logger.warning("Fanqie browser shutdown failed: %s", type(exc).__name__)
    if playwright is not None:
        try:
            await playwright.stop()
        except Exception as exc:
            logger.warning("Fanqie Playwright shutdown failed: %s", type(exc).__name__)
    if any((browser, playwright, manager, engine)):
        logger.info("Fanqie browser resources released")


async def shutdown_browser():
    """Idempotently release the shared Camoufox or Chromium runtime."""
    async with _browser_lock:
        await _shutdown_browser_locked()


async def _create_context(cookies: list[dict]):
    """创建带有 Cookie 的浏览器上下文。"""
    context = None
    try:
        browser = await _ensure_browser()
        context_options = {
            "viewport": {"width": 1440, "height": 900},
            "locale": "zh-CN",
            "timezone_id": "Asia/Shanghai",
            "permissions": [],
        }
        if _browser_engine != "camoufox":
            context_options["user_agent"] = (
                "Mozilla/5.0 (Windows NT 10.0; Win64; x64) "
                "AppleWebKit/537.36 (KHTML, like Gecko) "
                "Chrome/131.0.0.0 Safari/537.36"
            )
        context = await browser.new_context(**context_options)
        await context.set_extra_http_headers({
            "Accept-Language": "zh-CN,zh;q=0.9,en;q=0.8",
            "DNT": "1",
            "Sec-GPC": "1",
        })
        if _browser_engine != "camoufox":
            await context.add_init_script("""
                Object.defineProperty(navigator, 'webdriver', { get: () => undefined });
                Object.defineProperty(navigator, 'languages', { get: () => ['zh-CN', 'zh', 'en'] });
                Object.defineProperty(navigator, 'platform', { get: () => 'Win32' });
                window.chrome = window.chrome || { runtime: {} };
            """)
        if cookies:
            await context.add_cookies(cookies)
        return context
    except HTTPException:
        raise
    except Exception as exc:
        if context is not None:
            try:
                await context.close()
            except Exception:
                pass
        logger.error("Fanqie browser context creation failed: %s", type(exc).__name__)
        raise HTTPException(503, "浏览器自动化暂时不可用") from exc


# ── Cookie 验证 ───────────────────────────────────────────────────────────────

@router.post("/validate")
async def validate_cookies(req: CookiesRequest):
    """验证 Cookie 是否有效（能否访问作者后台）。"""
    cookies = _parse_cookies(req.cookies)
    if not cookies:
        raise HTTPException(400, "Cookie 字符串为空或格式错误")

    context = await _create_context(cookies)
    try:
        page = await context.new_page()
        await page.goto(WRITER_HOME, wait_until="domcontentloaded", timeout=30000)
        await page.wait_for_timeout(2000)

        current_url = page.url
        # 如果被重定向到登录页，则 Cookie 无效
        if "login" in current_url.lower():
            return {
                "valid": False,
                "reason": "Cookie 已过期或无效，页面被重定向到登录页",
                "redirect_url": _public_page_url(current_url),
            }

        return {
            "valid": True,
            "current_url": _public_page_url(current_url),
        }
    except Exception as e:
        logger.error("Cookie validation failed: %s", type(e).__name__)
        return {"valid": False, "reason": "番茄浏览器验证失败"}
    finally:
        await context.close()


# ── 登录页截图（用于手动扫码） ────────────────────────────────────────────────

@router.post("/login-screenshot")
async def get_login_screenshot(req: LoginScreenshotRequest):
    """获取登录页截图（包含二维码），用于用户在前端手动扫码。"""
    context = await _create_context([])
    try:
        page = await context.new_page()
        await page.goto(WRITER_LOGIN, wait_until="domcontentloaded", timeout=30000)
        await page.wait_for_timeout(3000)

        import base64
        screenshot = await page.screenshot(full_page=False)
        b64 = base64.b64encode(screenshot).decode("utf-8")

        return {
            "screenshot": f"data:image/png;base64,{b64}",
            "url": page.url,
            "hint": "请使用番茄小说 / 头条 APP 扫描二维码登录，然后从浏览器复制 Cookie",
        }
    except Exception as e:
        logger.error("Fanqie login screenshot failed: %s", type(e).__name__)
        raise HTTPException(502, "无法获取番茄登录页截图") from e
    finally:
        await context.close()


# ── 作品列表 ──────────────────────────────────────────────────────────────────

@router.post("/books")
async def list_books(req: CookiesRequest):
    """获取用户在番茄小说上的作品列表。"""
    cookies = _parse_cookies(req.cookies)
    if not cookies:
        raise HTTPException(400, "Cookie 不能为空")

    context = await _create_context(cookies)
    try:
        page = await context.new_page()
        await page.goto(WRITER_HOME, wait_until="domcontentloaded", timeout=30000)
        await page.wait_for_timeout(3000)

        current_url = page.url
        if "login" in current_url.lower():
            raise HTTPException(401, "Cookie 已过期，请重新登录获取")

        # Return a strict allow-list. Never expose the page's initial state,
        # which may contain account metadata unrelated to this project.
        books = await page.evaluate(r"""() => {
            const bookElements = document.querySelectorAll(
                '[class*="book-item"], [class*="work-item"], [class*="novel-item"], '
                + 'a[href*="/writer/book/"]'
            );
            const books = [];
            const seen = new Set();
            bookElements.forEach(el => {
                const container = el.closest('[class*="book-item"], [class*="work-item"], [class*="novel-item"]') || el;
                const linkEl = el.matches('a[href*="/writer/book/"]') ? el : container.querySelector('a[href*="/writer/book/"]');
                const href = linkEl ? (linkEl.getAttribute('href') || '') : '';
                const match = href.match(/\/writer\/book\/(\d+)/);
                if (!match || seen.has(match[1])) return;
                const titleEl = container.querySelector('[class*="title"], [class*="name"], h3, h4') || linkEl;
                const title = (titleEl?.textContent || '').trim().slice(0, 500);
                if (!title) return;
                seen.add(match[1]);
                books.push({title, book_id: match[1], href: href.slice(0, 500)});
            });
            return books.slice(0, 500);
        }""")

        return {
            "books": books if isinstance(books, list) else [],
            "page_url": current_url.split("?", 1)[0].split("#", 1)[0],
        }
    except HTTPException:
        raise
    except Exception as e:
        logger.error("Fanqie book listing failed: %s", type(e).__name__)
        raise HTTPException(502, "获取番茄作品列表失败") from e
    finally:
        await context.close()


# ── 单章上传 ──────────────────────────────────────────────────────────────────

@router.post("/upload")
async def upload_chapter(req: UploadRequest):
    """上传单个章节到番茄小说。

    流程:
    1. 打开作品的章节管理页
    2. 点击 "新建章节" 按钮
    3. 填入章节标题和正文
    4. 点击保存
    """
    # 从数据库获取 cookies（由 Go 层传递）
    # 这里由 Go handler 先查 DB，再把 cookies 放在请求体中转发
    raise HTTPException(501, "请通过 /fanqie/upload-with-cookies 端点上传")


@router.post("/upload-with-cookies")
async def upload_with_cookies(req: UploadWithCookiesRequest):
    """带 Cookie 的上传接口（由 Go handler 调用）。"""
    async with _book_upload_lock(req.book_id):
        try:
            return await _upload_with_cookies(req)
        except HTTPException as exc:
            return {
                "status": "failed",
                "chapter_id": str(req.chapter_id) if req.chapter_id else "",
                "fanqie_chapter_id": "",
                "error": _public_fanqie_error(exc.detail, "番茄自动化上传失败"),
            }


async def _upload_with_cookies(req: UploadWithCookiesRequest):
    cookies = _parse_cookies(req.cookies)
    if not cookies:
        raise HTTPException(400, "Cookie 字符串为空或格式错误")
    context = await _create_context(cookies)
    screenshot_b64 = ""
    chapter_id = str(req.chapter_id) if req.chapter_id else ""
    submission_started = False

    try:
        page = await context.new_page()

        # 1. 导航到作品的章节管理页
        book_url = f"{FANQIE_BASE}/writer/book/{req.book_id}"
        await page.goto(book_url, wait_until="domcontentloaded", timeout=30000)
        await page.wait_for_timeout(2000)

        if "login" in page.url.lower():
            raise HTTPException(401, "Cookie 已过期")

        # 2. 查找 "新建章节" / "添加章节" 按钮并点击
        new_chapter_btn = (
            page.get_by_text("新建章节")
            .or_(page.get_by_text("添加章节"))
            .or_(page.get_by_text("新增章节"))
            .or_(page.get_by_text("写新章节"))
            .or_(page.locator('[class*="new-chapter"], [class*="add-chapter"], button[class*="create"]'))
        )

        try:
            await new_chapter_btn.first.click(timeout=10000)
        except Exception:
            # 尝试备用方式: 查找任何包含 "新建" 或 "添加" 的按钮
            fallback = page.locator('button, a').filter(has_text=re.compile(r"新建|添加|新增|创建"))
            if await fallback.count() > 0:
                await fallback.first.click()
            else:
                import base64
                screenshot = await page.screenshot(full_page=False)
                screenshot_b64 = base64.b64encode(screenshot).decode("utf-8")
                raise HTTPException(
                    500,
                    "找不到新建章节按钮",
                )

        await page.wait_for_timeout(2000)

        # 3. 填写章节标题
        title_input = (
            page.locator('input[placeholder*="标题"], input[placeholder*="章节"]')
            .or_(page.locator('input[type="text"]').first)
        )
        try:
            await title_input.fill(req.title, timeout=5000)
        except Exception:
            # 尝试通过标签查找
            title_label = page.get_by_label("标题").or_(page.get_by_label("章节名"))
            await title_label.fill(req.title, timeout=5000)

        # 4. 填写章节正文
        # 番茄的编辑器可能是富文本编辑器 (contenteditable div) 或 textarea
        content_filled = False

        # 尝试 textarea
        textarea = page.locator('textarea[placeholder*="正文"], textarea[placeholder*="内容"], textarea')
        if await textarea.count() > 0:
            await textarea.first.fill(req.content)
            content_filled = True

        # 尝试 contenteditable 区域
        if not content_filled:
            editor = page.locator(
                '[contenteditable="true"], '
                '[class*="editor-content"], '
                '[class*="ql-editor"], '
                '[class*="ProseMirror"], '
                '[role="textbox"]'
            )
            if await editor.count() > 0:
                await editor.first.click()
                # 使用 keyboard 输入以触发编辑器事件
                await page.keyboard.insert_text(req.content)
                content_filled = True

        # 尝试通过 JS 直接设置
        if not content_filled:
            content_filled = await page.evaluate("""(text) => {
                // 尝试找到编辑器实例
                const editors = document.querySelectorAll(
                    '[contenteditable], textarea, .ql-editor, .ProseMirror'
                );
                for (const el of editors) {
                    if (el.tagName === 'TEXTAREA') {
                        el.value = text;
                        el.dispatchEvent(new Event('input', {bubbles: true}));
                    } else {
                        el.innerHTML = text.replace(/\\n/g, '<br>');
                        el.dispatchEvent(new Event('input', {bubbles: true}));
                    }
                    return true;
                }
                return false;
            }""", req.content)

        if not content_filled:
            raise HTTPException(500, "找不到可用的章节正文编辑器")

        # Read back a bounded text sample before submitting. This catches editors
        # that ignored synthetic input events without exposing the full chapter.
        filled_length = await page.evaluate("""() => {
            const el = document.querySelector(
                'textarea[placeholder*="正文"], textarea[placeholder*="内容"], textarea, '
                + '[contenteditable="true"], [class*="editor-content"], .ql-editor, .ProseMirror, [role="textbox"]'
            );
            if (!el) return 0;
            return ((el.value || el.innerText || el.textContent || '') + '').trim().length;
        }""")
        if filled_length < min(20, len(req.content)):
            raise HTTPException(500, "章节正文未正确写入编辑器")

        await page.wait_for_timeout(1000)

        # 5. 点击保存 / 发布按钮
        save_btn = (
            page.get_by_text("保存")
            .or_(page.get_by_text("发布"))
            .or_(page.get_by_text("提交"))
            .or_(page.locator('button[type="submit"]'))
        )
        try:
            submission_started = True
            await save_btn.first.click(timeout=5000)
        except Exception:
            fallback_save = page.locator('button').filter(
                has_text=re.compile(r"保存|发布|提交|确[认定]")
            )
            if await fallback_save.count() > 0:
                submission_started = True
                await fallback_save.first.click()
            else:
                raise HTTPException(500, "找不到保存或发布按钮")

        await page.wait_for_timeout(3000)

        # 6. 检查结果
        import base64
        screenshot = await page.screenshot(full_page=False)
        screenshot_b64 = base64.b64encode(screenshot).decode("utf-8")

        if "login" in page.url.lower():
            raise HTTPException(401, "Cookie 已过期")

        # Only inspect transient feedback components. Searching the entire page
        # for a generic word such as "成功" produces false positives.
        feedback = page.locator(
            '[role="alert"], [class*="toast"], [class*="message"], '
            '[class*="notification"], [class*="result"]'
        )
        feedback_text = ""
        for idx in range(min(await feedback.count(), 20)):
            try:
                feedback_text += " " + await feedback.nth(idx).inner_text(timeout=500)
            except Exception:
                continue
        success_indicators = ["成功", "已保存", "已发布", "已提交"]
        is_success = any(ind in feedback_text for ind in success_indicators)

        fanqie_chapter_id = _extract_fanqie_chapter_id(page.url, req.book_id)
        verified_success = is_success and bool(fanqie_chapter_id)

        return {
            "status": "success" if verified_success else "uncertain",
            "chapter_id": chapter_id,
            "fanqie_chapter_id": fanqie_chapter_id,
            "title": req.title,
            "current_url": _public_page_url(page.url),
            "screenshot": f"data:image/png;base64,{screenshot_b64}",
            "message": (
                "上传成功"
                if verified_success
                else "操作已执行，但缺少可验证的远端章节标识，请核对番茄后台"
            ),
        }

    except HTTPException as exc:
        if submission_started:
            public_error = _public_fanqie_error(exc.detail, "提交后无法确认远端结果")
            logger.warning("章节提交后的结果无法确认: %s", public_error)
            return {
                "status": "uncertain",
                "chapter_id": chapter_id,
                "fanqie_chapter_id": _extract_fanqie_chapter_id(page.url, req.book_id),
                "title": req.title,
                "current_url": _public_page_url(page.url),
                "error": public_error,
                "message": "提交后出现异常，请核对番茄后台，系统不会自动重试",
            }
        raise
    except Exception as e:
        logger.error("Fanqie chapter upload failed: %s", type(e).__name__)
        if submission_started:
            return {
                "status": "uncertain",
                "chapter_id": chapter_id,
                "fanqie_chapter_id": _extract_fanqie_chapter_id(page.url, req.book_id),
                "title": req.title,
                "current_url": _public_page_url(page.url),
                "error": "提交后无法确认远端结果",
                "message": "提交后连接中断，请核对番茄后台，系统不会自动重试",
            }
        raise HTTPException(502, "番茄自动化上传失败") from e
    finally:
        await context.close()


# ── 批量上传 ──────────────────────────────────────────────────────────────────

@router.post("/batch-upload")
async def batch_upload(req: BatchUploadRequest):
    """批量上传多个章节（顺序执行，每章之间有延迟）。"""
    results = []
    async with _book_upload_lock(req.book_id):
        for i, ch in enumerate(req.chapters):
            upload_req = UploadWithCookiesRequest(
                project_id=req.project_id,
                cookies=req.cookies,
                book_id=req.book_id,
                title=ch.title,
                content=ch.content,
                chapter_id=ch.chapter_id,
            )
            try:
                results.append(await _upload_with_cookies(upload_req))
            except HTTPException as exc:
                results.append({
                    "status": "failed",
                    "chapter_id": str(ch.chapter_id),
                    "title": ch.title,
                    "error": _public_fanqie_error(exc.detail, "番茄自动化上传失败"),
                })
            except Exception as exc:
                logger.error("Fanqie batch chapter upload failed: %s", type(exc).__name__)
                results.append({
                    "status": "failed",
                    "chapter_id": str(ch.chapter_id),
                    "title": ch.title,
                    "error": "番茄自动化上传失败",
                })

            if i < len(req.chapters) - 1:
                await asyncio.sleep(3)

    success_count = sum(1 for r in results if r.get("status") == "success")
    failed_count = sum(1 for r in results if r.get("status") == "failed")
    uncertain_count = sum(1 for r in results if r.get("status") == "uncertain")
    overall_status = "success"
    if uncertain_count:
        overall_status = "uncertain"
    elif failed_count:
        overall_status = "failed"
    return {
        "status": overall_status,
        "total": len(req.chapters),
        "success": success_count,
        "failed": failed_count,
        "uncertain": uncertain_count,
        "results": results,
    }


# ── 健康检查 ──────────────────────────────────────────────────────────────────

@router.get("/health")
async def fanqie_health():
    """检查 Playwright 浏览器是否可用。"""
    try:
        browser = await _ensure_browser()
        return {
            "status": "ok",
            "browser": _browser_engine or "unknown",
            "connected": browser.is_connected(),
        }
    except Exception as e:
        logger.error("Fanqie health check failed: %s", type(e).__name__)
        return {"status": "error", "message": "浏览器自动化暂时不可用"}
