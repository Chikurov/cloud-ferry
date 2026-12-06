#!/usr/bin/env python3
"""UI regression checks for the refreshed Cloud Ferry dashboard and auth flow.

This is a local Playwright check: it serves the repository, uses the demo
fixtures in preview.html, and does not need rclone or Umbrel. Run it after
changing the embedded web UI:

    python3 scripts/build_preview.py
    python3 scripts/ui_check.py
"""

from __future__ import annotations

import argparse
import http.server
import socketserver
import sys
import threading
from pathlib import Path

from playwright.sync_api import sync_playwright

ROOT = Path(__file__).resolve().parents[1]
CHROMIUM = Path("/Applications/Chromium.app/Contents/MacOS/Chromium")
VIEWPORT = {"width": 1100, "height": 800}


class QuietHandler(http.server.SimpleHTTPRequestHandler):
    def __init__(self, *args, directory=None, **kwargs):
        super().__init__(*args, directory=str(directory or ROOT), **kwargs)

    def log_message(self, *args):  # noqa: A003
        return


def serve(root: Path):
    handler = lambda *a, **k: QuietHandler(*a, directory=root, **k)  # noqa: E731
    httpd = socketserver.ThreadingTCPServer(("127.0.0.1", 0), handler)
    httpd.allow_reuse_address = True
    threading.Thread(target=httpd.serve_forever, daemon=True).start()
    host, port = httpd.server_address
    return httpd, f"http://{host}:{port}"


def open_page(browser, base: str, path: str, theme: str = "dark"):
    context = browser.new_context(
        viewport=VIEWPORT,
        locale="ru-RU",
        color_scheme=theme,
        permissions=["clipboard-read", "clipboard-write"],
    )
    page = context.new_page()
    page.goto(base + path, wait_until="networkidle")
    page.wait_for_function(
        "() => { const b = document.querySelector('#boot-view'); return !b || b.hidden; }"
    )
    return context, page


def check(failures, condition, message):
    if not condition:
        failures.append(message)


def run(browser, base: str) -> list[str]:
    failures = []

    # Header, compact list, inline details and the downloads action.
    context, page = open_page(browser, base, "/preview.html?shot=downloads&freeze=1&lang=ru&theme=dark")
    page.wait_for_selector("#job-list .job-row")
    check(failures, page.locator(".account-pill").count() == 1, "header: expected one account pill")
    check(failures, page.locator(".account-name").first.inner_text().strip() == "alex.demo", "header: wrong account name")
    check(failures, page.locator(".account-menu summary").first.inner_text().strip() == "⋮", "header: account menu must be vertical")
    check(failures, page.locator("#settings-button").is_visible(), "header: settings button is missing")
    check(failures, page.locator("#downloads-head").is_visible(), "downloads: heading is missing")
    check(failures, "surface-card" in (page.locator("#job-list").get_attribute("class") or ""), "surfaces: job panel must use surface-card")
    check(failures, "title-page" in (page.locator(".downloads-title").get_attribute("class") or ""), "typography: downloads title must use the page-title role")
    title_style = page.locator(".downloads-title").evaluate("el => ({size: getComputedStyle(el).fontSize, weight: getComputedStyle(el).fontWeight})")
    check(failures, title_style["size"] == "24px" and title_style["weight"] == "700", f"typography: downloads title style is {title_style}")
    check(failures, page.locator("#flow-start-add").is_visible(), "downloads: plus action is missing")
    check(failures, page.locator("#flow-start").is_visible() is False, "downloads: empty-state action must be hidden")
    panel = page.locator("#job-list").bounding_box()
    check(failures, bool(panel) and panel["width"] <= 560.5, f"downloads: panel width is {panel and panel['width']}")
    check(failures, page.locator(".job-files-toggle").first.evaluate("el => !!el.closest('.task-stats')"), "downloads: details must be inline with metadata")
    task_head = page.locator("#job-list .job-row .task-head").first.bounding_box()
    progress = page.locator("#job-list .job-row .progress").first.bounding_box()
    check(failures, bool(task_head and progress) and progress["y"] >= task_head["y"] + task_head["height"] + 4, "downloads: pause button must not touch the progress bar")
    for selector in ("#settings-button", "#add-account"):
        classes = page.locator(selector).get_attribute("class") or ""
        check(failures, all(name in classes.split() for name in ("btn", "btn--outline", "btn--icon", "btn--circle")), f"controls: {selector} must use the shared icon button")
    add_classes = page.locator("#flow-start-add").get_attribute("class") or ""
    check(failures, all(name in add_classes.split() for name in ("btn", "btn--primary", "btn--icon", "btn--circle")), "controls: download plus must use the shared icon button")
    page.locator("#flow-start-add").click()
    page.wait_for_selector("#folder-dialog[open]")
    page.keyboard.press("Escape")
    context.close()

    # Empty state: no heading copy, only the new-download action.
    context, page = open_page(browser, base, "/preview.html?shot=home&freeze=1&lang=ru&theme=dark")
    page.wait_for_selector("#job-list .job-row")
    page.evaluate("() => { window.__CF_DEMO__.jobs.splice(0, window.__CF_DEMO__.jobs.length); }")
    page.wait_for_function("() => document.querySelectorAll('#job-list .job-row').length === 0", timeout=8000)
    page.wait_for_function("() => !document.querySelector('#home-empty').hidden")
    check(failures, page.locator("#flow-start").is_visible(), "empty: new-download action is missing")
    check(failures, page.locator("#flow-start").inner_text().strip() == "Новая загрузка", "empty: wrong action label")
    check(failures, "empty-state" in (page.locator("#home-empty").get_attribute("class") or ""), "empty: home empty must use empty-state")
    check(failures, page.locator("#downloads-head").is_visible() is False, "empty: downloads heading must be hidden")
    check(failures, page.locator("#job-list").is_visible() is False, "empty: job panel must be hidden")
    check(failures, "Пока нет загрузок" not in page.locator("#home-view").inner_text(), "empty: old empty-state copy is still visible")
    page.locator("#flow-start").click()
    page.wait_for_selector("#folder-dialog[open]")
    page.keyboard.press("Escape")
    context.close()

    # Account switching and the account menu.
    context, page = open_page(browser, base, "/preview.html?shot=home&freeze=1&lang=ru&theme=dark")
    page.wait_for_selector(".account-pill")
    page.evaluate(
        """() => window.__CF_DEMO__.accounts.push({
          id: 'second', login: 'studio.demo', name: 'Яндекс Диск',
          provider: 'yandex-token', status: 'ok'
        })"""
    )
    page.wait_for_function("() => document.querySelectorAll('.account-pill').length === 2", timeout=8000)
    page.wait_for_timeout(300)
    page.locator(".account-pill").first.locator(".account-select").click()
    page.wait_for_function("() => document.querySelector('.account-pill.is-active .account-name')?.textContent === 'alex.demo'")
    page.wait_for_timeout(200)
    page.locator(".account-pill").nth(1).locator(".account-select").click()
    page.wait_for_function("() => document.querySelector('.account-pill.is-active .account-name')?.textContent === 'studio.demo'")
    page.locator(".account-pill.is-active .account-menu summary").click()
    check(failures, page.locator(".account-pill.is-active .account-pop").is_visible(), "accounts: menu did not open")
    check(failures, page.locator(".account-pill.is-active .account-pop .menu-item--danger").count() == 1, "menus: account action must use menu-item")
    pill_box = page.locator(".account-pill.is-active").bounding_box()
    pop_box = page.locator(".account-pill.is-active .account-pop").bounding_box()
    check(failures, bool(pill_box and pop_box) and pop_box["y"] >= pill_box["y"] + pill_box["height"] + 4, "accounts: menu must have a visible gap below the chip")
    check(failures, bool(pop_box) and pop_box["width"] <= 180, "accounts: menu must stay compact")
    menu_text = page.locator(".account-pill.is-active .account-pop").inner_text()
    check(failures, "Отключить" in menu_text, "accounts: menu is missing disconnect")
    check(failures, "Подключить ещё" not in menu_text, "accounts: add action is duplicated in the menu")
    check(failures, "Переключить" not in menu_text, "accounts: switching is duplicated in the menu")
    check(failures, page.locator("#add-account").is_visible(), "accounts: single add-account button is missing")
    page.keyboard.press("Escape")
    page.locator("#settings-button").click()
    check(failures, page.locator("#account-dialog").is_visible(), "accounts: settings did not open")
    check(failures, page.locator("#account-dialog .segmented").count() == 2, "settings: theme/language must use the shared segmented control")
    check(failures, page.locator("#account-dialog .segmented--compact").count() == 2, "settings: theme/language must use compact mode")
    check(failures, page.locator("#account-dialog .account-fact dt").first.evaluate("el => getComputedStyle(el).textTransform") == "none", "typography: account labels must not be uppercase")
    check(failures, "title-section" in (page.locator("#account-dialog .account-theme-title").first.get_attribute("class") or ""), "typography: settings rows must use the section-title role")
    section_style = page.locator("#account-dialog .account-theme-title").first.evaluate("el => ({size: getComputedStyle(el).fontSize, weight: getComputedStyle(el).fontWeight})")
    check(failures, section_style["size"] == "14px" and section_style["weight"] == "600", f"typography: settings title style is {section_style}")
    check(failures, page.locator("#account-dialog .segmented-option").count() == 4, "settings: wrong segmented option count")
    check(failures, page.locator("#add-account").evaluate("el => el.nextElementSibling?.id === 'account-switcher'"), "accounts: add button must be before accounts")
    page.locator('#account-dialog [data-theme-value="light"]').click()
    page.wait_for_function("() => document.documentElement.getAttribute('data-theme') === 'light'")
    page.locator('#account-dialog [data-theme-value="dark"]').click()
    page.wait_for_function("() => document.documentElement.getAttribute('data-theme') === 'dark'")
    page.keyboard.press("Escape")
    page.locator("#add-account").click()
    page.wait_for_function("() => location.hash === '#/setup'")
    page.wait_for_selector("#setup-view:visible")
    check(failures, page.locator("#setup-view").is_visible(), "accounts: connect-another did not open setup")
    context.close()

    # Touch-sized account menu item.
    context = browser.new_context(viewport={"width": 390, "height": 844}, has_touch=True, locale="ru-RU", color_scheme="dark")
    page = context.new_page()
    page.goto(base + "/preview.html?shot=downloads&freeze=1&lang=ru&theme=dark", wait_until="networkidle")
    page.wait_for_selector(".account-menu summary")
    page.locator(".account-menu summary").first.click()
    item = page.locator(".account-pop .menu-item").bounding_box()
    check(failures, bool(item) and item["height"] >= 44, f"accounts: coarse-pointer menu item is {item and item['height']}")
    summary = page.locator(".account-menu summary").first.bounding_box()
    check(failures, bool(summary) and summary["width"] >= 44 and summary["height"] >= 44, f"accounts: coarse-pointer menu trigger is {summary and (summary['width'], summary['height'])}")
    page.locator("#settings-button").click()
    compact = page.locator("#account-dialog .segmented--compact .segmented-option").first.bounding_box()
    check(failures, bool(compact) and compact["height"] >= 44, f"settings: coarse-pointer compact option is {compact and compact['height']}")
    page.goto(base + "/preview.html?shot=connect&freeze=1&lang=ru&theme=dark&manual#/setup", wait_until="networkidle")
    page.wait_for_selector(".setup-card .segmented-option")
    method = page.locator(".setup-card .segmented-option").first.bounding_box()
    check(failures, bool(method) and method["height"] >= 44, f"auth: coarse-pointer method switch is {method and method['height']}")
    context.close()

    # QR setup: compact card, inline link, scope copy and footer action.
    context, page = open_page(browser, base, "/preview.html?shot=connect&freeze=1&lang=ru&theme=dark&manual#/setup")
    page.wait_for_selector("#setup-title")
    check(failures, page.locator("#setup-title").inner_text().strip() == "Вход", "auth: wrong title")
    check(failures, "surface-card" in (page.locator(".setup-card").get_attribute("class") or ""), "surfaces: auth card must use surface-card")
    check(failures, page.locator(".setup-card .segmented").count() == 1, "auth: method switch must use the shared segmented control")
    check(failures, page.locator(".setup-lead").count() == 0, "auth: redundant lead is present")
    check(failures, page.locator("#setup-view .setup-lang").count() == 0, "auth: language switch is still on setup")
    check(failures, page.locator("#setup-next").is_visible(), "auth: QR footer action is hidden")
    check(failures, page.locator("#setup-next").inner_text().strip() == "Сохранить и получить QR", "auth: wrong QR action")
    check(failures, page.locator("#yandex-setup-save").count() == 0, "auth: duplicate QR action is present")
    check(failures, page.locator("#f-client").get_attribute("placeholder") in (None, ""), "auth: ID field has a hint")
    check(failures, page.locator("#f-secret").get_attribute("placeholder") in (None, ""), "auth: secret field has a hint")
    check(failures, page.locator("a[href='https://oauth.yandex.ru/client/new']").count() == 1, "auth: app link is missing")
    page.locator("#copy-client-scope").click()
    page.wait_for_timeout(150)
    copied = page.evaluate("() => navigator.clipboard.readText()")
    check(failures, copied == "cloud_api:disk.read", f"auth: copied {copied!r}")
    page.locator("#method-webdav").click()
    page.wait_for_timeout(200)
    check(failures, page.locator("#f-user").get_attribute("placeholder") == "Без @yandex.ru", "auth: login hint is not inside the field")
    check(failures, page.locator("#f-user").evaluate("el => getComputedStyle(el).height") == "44px", "auth: login field must use the shared 44px control height")
    check(failures, page.locator("#f-user").evaluate("el => getComputedStyle(el.closest('.control').querySelector('.control-label')).textTransform") == "none", "auth: field labels must use sentence case")
    check(failures, "alert" in (page.locator("#setup-error").get_attribute("class") or ""), "auth: setup feedback must use the shared alert base")
    check(failures, page.locator("#setup-next").inner_text().strip() == "Подключиться", "auth: wrong login action")
    help_text = page.locator(".webdav-help").inner_text()
    check(failures, "Нужна подписка Яндекс 360" in help_text, "auth: subscription help is missing")
    check(failures, "Создать пароль" in help_text, "auth: create-password link is missing")
    context.close()

    # While the QR code is waiting, cancellation belongs to the QR panel only.
    context, page = open_page(browser, base, "/preview.html?shot=connect&freeze=1&lang=ru&theme=dark#/setup")
    page.wait_for_selector("#yandex-cancel")
    check(failures, page.locator("#setup-actions").is_visible() is False, "auth: footer actions are still visible during QR waiting")
    check(failures, page.locator("#setup-back").is_visible() is False, "auth: duplicate footer cancel is still visible during QR waiting")
    context.close()
    return failures


def main() -> int:
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--chromium", type=Path, default=CHROMIUM)
    args = parser.parse_args()

    httpd, base = serve(ROOT)
    failures: list[str] = []
    try:
        with sync_playwright() as p:
            launch = {"headless": True, "args": ["--hide-scrollbars", "--disable-lcd-text", "--font-render-hinting=none"]}
            if args.chromium.exists():
                launch["executable_path"] = str(args.chromium)
            browser = p.chromium.launch(**launch)
            failures = run(browser, base)
            browser.close()
    finally:
        httpd.shutdown()

    if failures:
        print("FAIL")
        for failure in failures:
            print(" -", failure)
        return 1
    print("UI checks OK")
    return 0


if __name__ == "__main__":
    raise SystemExit(main())
