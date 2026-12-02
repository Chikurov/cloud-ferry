#!/usr/bin/env python3
"""English UI coverage smoke test for the Cloud Ferry preview.

Dev-only: uses Playwright and the system Chromium, is not loaded by the app.
Serves the repository, opens main product screens with ?lang=en, and fails if
any Cyrillic remains outside user-data nodes. Also checks that user names
("Настройки", "Семья 3,2 ГБ.jpg", "100 папок") survive translation and that the
default Russian mode is unchanged.

Usage:
  python3 scripts/i18n_check.py
  python3 scripts/i18n_check.py --chromium /path/to/Chromium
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

SKIP = (
    "[data-i18n-skip],#account-login,#account-cell-login,#live,#flow-live,"
    "#folder-path,.folder-row-name,.file-name,.review-path,.review-chip,"
    ".job-file-path,.now-failure-list li"
)
# User data used by the scenarios below. It is removed from each audited
# string before the Cyrillic check; mixed UI + name strings are covered too.
USER_DATA = ["Настройки", "Семья 3,2 ГБ.jpg", "100 папок", "alex.demo"]

AUDIT_JS = """([skip, allowed]) => {
  const clean = (s) => { for (const a of allowed) s = s.split(a).join(''); return s; };
  const bad = [];
  const walker = document.createTreeWalker(document.body, NodeFilter.SHOW_TEXT);
  while (walker.nextNode()) {
    const node = walker.currentNode;
    const parent = node.parentElement;
    if (!parent || parent.closest(skip) || parent.closest('script,style,textarea')) continue;
    if (/[\\u0400-\\u04FF]/.test(clean(node.nodeValue))) {
      bad.push('TEXT: ' + node.nodeValue.trim().replace(/\\s+/g, ' '));
    }
  }
  for (const element of document.querySelectorAll('*')) {
    for (const attr of element.attributes) {
      if (element.closest(skip)) continue;
      if (/[\\u0400-\\u04FF]/.test(clean(attr.value))) {
        bad.push('ATTR ' + element.tagName + ' ' + attr.name + '=' + attr.value.replace(/\\s+/g, ' '));
      }
    }
  }
  return [...new Set(bad)];
}"""


class QuietHandler(http.server.SimpleHTTPRequestHandler):
    def __init__(self, *args, directory=None, **kwargs):
        super().__init__(*args, directory=str(directory or ROOT), **kwargs)

    def log_message(self, format, *args):  # noqa: A003
        return


def serve(root: Path) -> tuple[socketserver.TCPServer, str]:
    handler = lambda *a, **k: QuietHandler(*a, directory=root, **k)  # noqa: E731
    httpd = socketserver.ThreadingTCPServer(("127.0.0.1", 0), handler)
    httpd.allow_reuse_address = True
    threading.Thread(target=httpd.serve_forever, daemon=True).start()
    host, port = httpd.server_address
    return httpd, f"http://{host}:{port}"


def audit(page, label: str, failures: list[str]) -> None:
    page.wait_for_function("() => document.documentElement.getAttribute('data-i18n-ready') === 'en'")
    lang = page.evaluate("() => document.documentElement.lang")
    if lang != "en":
        failures.append(f"{label}: document.lang={lang!r}, expected 'en'")
    bad = page.evaluate(AUDIT_JS, [SKIP, USER_DATA])
    if bad:
        failures.append(f"{label}: Cyrillic outside user data: {bad[:6]}")
        print(f"FAIL {label}")
        for item in bad[:10]:
            print("  ", item)
    else:
        print(f"OK   {label}")


def expect_text(page, selector: str, expected: str, label: str, failures: list[str]) -> None:
    actual = page.locator(selector).first.inner_text().strip()
    if actual != expected:
        failures.append(f"{label}: {selector} = {actual!r}, expected {expected!r}")


def expect_contains(page, selector: str, expected: str, label: str, failures: list[str]) -> None:
    actual = page.locator(selector).first.inner_text()
    if expected not in actual:
        failures.append(f"{label}: {selector} does not contain {expected!r}: {actual!r}")


def expect_attr(page, selector: str, name: str, expected: str, label: str, failures: list[str]) -> None:
    actual = page.locator(selector).first.get_attribute(name)
    if actual != expected:
        failures.append(f"{label}: {selector}[{name}] = {actual!r}, expected {expected!r}")


def expect_attr_contains(page, selector: str, name: str, expected: str, label: str, failures: list[str]) -> None:
    actual = page.locator(selector).first.get_attribute(name) or ""
    if expected not in actual:
        failures.append(f"{label}: {selector}[{name}] does not contain {expected!r}: {actual!r}")


def open_preview(page, base: str, path: str) -> None:
    page.goto(base + path, wait_until="networkidle")
    page.wait_for_function(
        """() => {
          const boot = document.querySelector('#boot-view');
          return !boot || boot.hidden;
        }"""
    )


def inject_cyrillic_cloud_data(page) -> None:
    """Add a Cyrillic folder and file to the demo cloud responses."""
    page.evaluate(
        """() => {
          const original = window.fetch;
          window.fetch = async (url, opts) => {
            const response = await original(url, opts);
            const text = String(url);
            if (text.includes('/folders?') && text.includes('path=')) {
              const data = await response.clone().json();
              if (Array.isArray(data.dirs) && data.dirs.some((item) => item.name === 'Photos')
                  && !data.dirs.some((item) => item.name === 'Настройки')) {
                data.dirs.push({ name: 'Настройки' });
              }
              return new Response(JSON.stringify(data), {
                status: response.status,
                headers: { 'Content-Type': 'application/json' },
              });
            }
            if (text.includes('/files?') && text.includes('path=Photos')) {
              const data = await response.clone().json();
              if (Array.isArray(data.files)) {
                data.files.push({ name: 'Семья 3,2 ГБ.jpg', size: 123456, modified: '2026-11-30T12:00:00Z' });
              }
              return new Response(JSON.stringify(data), {
                status: response.status,
                headers: { 'Content-Type': 'application/json' },
              });
            }
            return response;
          };
        }"""
    )


def run(browser, base: str) -> list[str]:
    failures: list[str] = []

    # Home, account panel, exit dialog, live files, pause toast.
    page = browser.new_page(viewport=VIEWPORT)
    open_preview(page, base, "/preview.html?shot=downloads&freeze=1&lang=en")
    templates = page.evaluate(
        """() => {
          const t = window.CloudFerryI18n;
          return [
            t.format('Идёт скачивание: {source}', {source: 'Настройки'}),
            t.format('Выбрана вся папка «{name}»', {name: 'Скачать'}),
            t.format('Объём: {files} · {size}', {files: '3,2 ГБ', size: '3,2 ГБ'}),
            t.translateWithData('Скачивание приостановлено. Настройки · /downloads/test', ['Настройки', '/downloads/test']),
            t.translateWithData('Скачивание приостановлено. Скачать · /downloads/3,2 ГБ', ['Скачать', '/downloads/3,2 ГБ']),
          ];
        }"""
    )
    expected_templates = [
        "Downloading: Настройки",
        "The whole folder “Скачать” is selected",
        "Size: 3,2 ГБ · 3,2 ГБ",
        "Download paused. Настройки · /downloads/test",
        "Download paused. Скачать · /downloads/3,2 ГБ",
    ]
    if templates != expected_templates:
        failures.append(f"dynamic templates: {templates!r}, expected {expected_templates!r}")
    expect_text(page, "#flow-start", "Download", "home", failures)
    expect_text(page, "#account-cell-login", "alex.demo", "home", failures)
    expect_text(page, "#job-list .job-row h2", "Photos", "home", failures)
    expect_attr(page, "#drive-picker", "aria-label", "Active disk. Click to switch", "home", failures)
    audit(page, "home", failures)
    page.reload(wait_until="networkidle")
    page.wait_for_function("() => document.documentElement.getAttribute('data-i18n-ready') === 'en'")
    expect_attr(page, "#drive-picker", "aria-label", "Active disk. Click to switch", "home reload", failures)
    audit(page, "home reload", failures)
    page.locator("#account-chip").click()
    expect_text(page, "#account-dialog .modal-title", "Settings", "account", failures)
    audit(page, "account", failures)
    page.keyboard.press("Escape")
    page.locator(".drive-menu summary").click()
    page.locator('[data-action="exit"]').click()
    expect_text(page, "#exit-title", "Sign out of alex.demo?", "exit", failures)
    audit(page, "exit", failures)
    page.keyboard.press("Escape")
    page.locator(".job-files-toggle").first.click()
    audit(page, "job files", failures)
    page.locator(".job-row .task-head button").first.click()
    page.wait_for_timeout(900)
    # The server accepts the stop before the engine confirms it: the first
    # answer is "Stopping…", not a premature "Paused".
    expect_contains(page, "#toasts .toast", "Stopping…", "stop accepted toast", failures)
    page.wait_for_timeout(3200)
    stop_toasts = page.locator("#toasts .toast").all_inner_texts()
    if not any("Download paused" in text for text in stop_toasts):
        failures.append(f"pause toast: expected a paused toast after the stop settled, got {stop_toasts!r}")
    audit(page, "pause toast", failures)
    page.close()

    # The public localization API must be a no-op in Russian: only interpolate.
    page = browser.new_page(viewport=VIEWPORT)
    open_preview(page, base, "/preview.html?shot=downloads&freeze=1&lang=ru")
    ru_templates = page.evaluate(
        """() => {
          const t = window.CloudFerryI18n;
          return [
            t.format('Выбрана вся папка «{name}»', {name: 'Фото'}),
            t.translate('Идёт скачивание: Настройки'),
            t.translateWithData('Скачивание приостановлено. Настройки · /downloads/test', ['Настройки', '/downloads/test']),
          ];
        }"""
    )
    expected_ru = [
        "Выбрана вся папка «Фото»",
        "Идёт скачивание: Настройки",
        "Скачивание приостановлено. Настройки · /downloads/test",
    ]
    if ru_templates != expected_ru:
        failures.append(f"RU templates: {ru_templates!r}, expected {expected_ru!r}")
    audit_ru = page.evaluate("() => document.documentElement.lang")
    if audit_ru != "ru":
        failures.append(f"RU templates: lang={audit_ru!r}")
    page.close()

    # A user name matching a UI word must not mask the toast title.
    page = browser.new_page(viewport=VIEWPORT)
    open_preview(page, base, "/preview.html?shot=downloads&freeze=1&lang=en")
    page.evaluate(
        """() => showToast({
          type: 'warn',
          title: 'Скачивание приостановлено',
          message: 'Скачивание · /downloads/test',
          userData: ['Скачивание'],
        })"""
    )
    expect_text(page, "#toasts .toast-title", "Download paused", "toast title", failures)
    expect_contains(page, "#toasts .toast-message", "Скачивание · /downloads/test", "toast user data", failures)
    page.close()


    # New statuses have labels, and their actions match the server contract:
    # stopping/verifying offer no Resume, partial offers the existing Retry.
    page = browser.new_page(viewport=VIEWPORT)
    open_preview(page, base, "/preview.html?shot=downloads&freeze=1&lang=en")
    page.evaluate(
        """() => {
          const job = window.__CF_DEMO__.jobs[0];
          job.sourcePaths = ['Photos'];
          job.sourceFiles = [];
          job.dest = '/downloads/Photos';
          job.status = 'stopping';
          job.stoppingUntil = Date.now() + 86400000;
        }"""
    )
    page.wait_for_timeout(3200)
    expect_text(page, "#job-list .job-row .task-stats span:nth-child(2)", "Stopping…", "stopping label", failures)
    if page.locator("#job-list .job-row .task-head button").first.is_visible():
        failures.append("stopping label: the action button must not offer Resume or a second stop")
    audit(page, "stopping label", failures)
    page.evaluate(
        """() => {
          const job = window.__CF_DEMO__.jobs[0];
          job.status = 'partial';
          job.errorTitle = 'Скачались не все файлы';
          job.errorAdvice = 'Нажмите «Продолжить»: недостающие файлы будут скачаны без перезаписи существующих.';
        }"""
    )
    page.wait_for_timeout(3200)
    expect_text(page, "#job-list .job-row .task-stats span:nth-child(2)", "Completed with skips", "partial label", failures)
    expect_attr(page, "#job-list .job-row .task-head button", "aria-label", "Retry · Photos", "partial action", failures)
    expect_attr(page, "#job-list .job-row .task-head button", "data-action", "resume", "partial action", failures)
    audit(page, "partial label", failures)
    page.evaluate(
        """() => {
          const job = window.__CF_DEMO__.jobs[0];
          job.check = { differ: 1, missingOnDst: 2, broken: 0 };
          job.errorAdvice = 'Повторите: недостающие файлы будут скачаны, существующие — не перезаписаны. Если файл отличается, выберите другую папку.';
        }"""
    )
    page.wait_for_timeout(3200)
    expect_attr(page, "#job-list .job-row .task-head button", "data-action", "change-dest", "partial differ action", failures)
    expect_attr(page, "#job-list .job-row .task-head button", "aria-label", "Another folder · Photos", "partial differ action", failures)
    audit(page, "partial differ", failures)
    page.evaluate(
        """() => {
          const job = window.__CF_DEMO__.jobs[0];
          job.status = 'verifying';
        }"""
    )
    page.wait_for_timeout(3200)
    expect_text(page, "#job-list .job-row .task-stats span:nth-child(2)", "Verifying files", "verifying label", failures)
    if page.locator("#job-list .job-row .task-head button").first.is_visible():
        failures.append("verifying label: the action button must not be shown")
    if page.locator("#job-list .job-row .job-files-toggle").first.is_visible():
        failures.append("verifying label: the file list toggle must not promise a finished list")
    audit(page, "verifying label", failures)
    page.close()

    # Setup / QR / WebDAV / manual.
    page = browser.new_page(viewport=VIEWPORT)
    open_preview(page, base, "/preview.html?shot=connect&freeze=1&lang=en#/setup")
    expect_text(page, "#setup-title", "Sign in to Cloud Ferry", "setup", failures)
    audit(page, "setup yandex", failures)
    page.locator("#method-webdav").click()
    page.locator("#setup-next").click()
    page.wait_for_timeout(300)
    expect_contains(page, ".control-error", "Enter your login.", "setup webdav", failures)
    audit(page, "setup webdav", failures)
    page.close()

    page = browser.new_page(viewport=VIEWPORT)
    open_preview(page, base, "/preview.html?shot=connect&freeze=1&lang=en&manual#/setup")
    expect_contains(page, "#setup-body", "QR sign-in is not configured yet.", "setup manual", failures)
    audit(page, "setup manual", failures)
    page.close()

    # User data in job title/path, failure list, account login, exit title and toast.
    page = browser.new_page(viewport=VIEWPORT)
    open_preview(page, base, "/preview.html?shot=downloads&freeze=1&lang=en")
    page.evaluate(
        """() => {
          const demo = window.__CF_DEMO__;
          const job = demo.jobs[0];
          job.sourcePaths = ['Настройки'];
          job.sourceFiles = [];
          job.dest = '/downloads/Семья 3,2 ГБ.jpg';
          job.status = 'failed';
          job.errorTitle = 'Скачивание не завершено';
          job.errorAdvice = 'Проверьте место на сервере и повторите.';
          job.failures = ['/downloads/Настройки/Семья 3,2 ГБ.jpg'];
          job.failureCount = 1;
          demo.accounts[0].login = 'Семья 3,2 ГБ.jpg';
        }"""
    )
    page.wait_for_timeout(3200)
    expect_text(page, "#job-list .job-row h2", "Настройки", "user data", failures)
    expect_text(page, "#account-cell-login", "Семья 3,2 ГБ.jpg", "user data", failures)
    expect_attr(page, "#job-list .job-row .task-head button", "aria-label", "Retry · Настройки", "user data", failures)
    expect_attr(page, "#job-list .job-row .job-progress", "aria-label", "Настройки", "user data", failures)
    expect_contains(page, "#job-list .job-row .now-failures", "/downloads/Настройки/Семья 3,2 ГБ.jpg", "user data", failures)
    expect_contains(page, "#toasts .toast", "/downloads/Семья 3,2 ГБ.jpg", "user data", failures)
    page.locator(".drive-menu summary").click()
    page.locator('[data-action="exit"]').click()
    expect_contains(page, "#exit-title", "Семья 3,2 ГБ.jpg", "user data exit", failures)
    audit(page, "user data job/login/exit", failures)
    page.keyboard.press("Escape")

    # Multi-source h2 is a UI counter, not a user name: it must translate.
    page.evaluate(
        """() => {
          const job = window.__CF_DEMO__.jobs[0];
          job.sourcePaths = ['Настройки', 'Фотографии'];
          job.sourceFiles = [];
          job.excludedFolders = [];
          job.dest = '/downloads/New';
          job.status = 'running';
        }"""
    )
    page.wait_for_timeout(3200)
    expect_text(page, "#job-list .job-row h2", "Folders: 2", "multi-source job", failures)
    expect_attr(page, "#job-list .job-row .task-head button", "aria-label", "Pause · Folders: 2", "multi-source job", failures)
    expect_attr(page, "#job-list .job-row .job-progress", "aria-label", "Folders: 2", "multi-source job", failures)
    audit(page, "multi-source job", failures)
    page.evaluate(
        """() => {
          const job = window.__CF_DEMO__.jobs[1];
          job.sourcePaths = ['Настройки', 'Фотографии'];
          job.sourceFiles = [];
          job.excludedFolders = [];
          job.dest = '/downloads/New';
          job.status = 'failed';
          job.errorTitle = 'Скачивание не завершено';
          job.errorAdvice = 'Проверьте место на сервере и повторите.';
        }"""
    )
    page.wait_for_timeout(3200)
    toasts = page.locator("#toasts .toast").all_inner_texts()
    if not any("Folders: 2 · /downloads/New" in text for text in toasts):
        failures.append(f"multi-source toast: expected counter toast, got {toasts!r}")
    audit(page, "multi-source toast", failures)

    # One-folder toast must translate the counter while preserving the path.
    page.evaluate("() => document.querySelectorAll('#toasts .toast').forEach((el) => el.remove())")
    page.evaluate(
        """() => {
          const job = window.__CF_DEMO__.jobs[1];
          job.sourcePaths = ['Photos'];
          job.sourceFiles = [];
          job.excludedFolders = [];
          job.dest = '/downloads/Photos';
          job.status = 'canceled';
        }"""
    )
    page.wait_for_timeout(3200)
    one_toasts = page.locator("#toasts .toast").all_inner_texts()
    if not any("Folders: 1 · /downloads/Photos" in text for text in one_toasts):
        failures.append(f"one-folder toast: expected translated counter, got {one_toasts!r}")
    if any("Папок: 1" in text for text in one_toasts):
        failures.append(f"one-folder toast: counter was protected as user data: {one_toasts!r}")
    audit(page, "one-folder toast", failures)

    # Whole-disk job title is UI + quoted exclusions and also translates.
    page.evaluate(
        """() => {
          const job = window.__CF_DEMO__.jobs[0];
          job.sourcePaths = [];
          job.sourceFiles = [];
          job.excludedFolders = ['Настройки'];
          job.status = 'failed';
          job.errorTitle = 'Скачивание не завершено';
          job.errorAdvice = 'Проверьте место на сервере и повторите.';
        }"""
    )
    page.wait_for_timeout(3200)
    expect_contains(page, "#job-list .job-row h2", "Entire disk except", "whole-disk job", failures)
    expect_contains(page, "#job-list .job-row h2", "Настройки", "whole-disk job", failures)
    expect_attr_contains(page, "#job-list .job-row .task-head button", "aria-label", "Retry · Entire disk except", "whole-disk job", failures)
    audit(page, "whole-disk job", failures)
    page.close()

    # Real source tree + file list + review chips with Cyrillic user data.
    page = browser.new_page(viewport=VIEWPORT)
    open_preview(page, base, "/preview.html?shot=select&freeze=1&lang=en")
    inject_cyrillic_cloud_data(page)
    page.locator("#flow-start").click()
    page.wait_for_selector('#flow-source-tree .folder-row-name[title="/Настройки"]')
    expect_text(page, '#flow-source-tree .folder-row-name[title="/Настройки"]', "Настройки", "source tree", failures)
    page.locator('#flow-source-tree .folder-check[data-path="Настройки"]').check(force=True)
    page.locator('#flow-source-tree .folder-files-toggle[data-preview="Photos"]').click()
    page.wait_for_selector('#flow-source-tree .file-name[title="Семья 3,2 ГБ.jpg"]')
    expect_text(page, '#flow-source-tree .file-name[title="Семья 3,2 ГБ.jpg"]', "Семья 3,2 ГБ.jpg", "file list", failures)
    page.locator('#flow-source-tree .file-check[data-file="Photos/Семья 3,2 ГБ.jpg"]').check(force=True)
    audit(page, "source tree / file list", failures)
    page.locator("#folder-choose").click()
    page.wait_for_timeout(1800)
    expect_text(page, ".review-value--source", "Folders: 1 · Individual files: 1", "review", failures)
    expect_text(page, "#review-body .review-chip", "/Настройки", "review chips", failures)
    expect_text(page, "#review-body .review-chip:nth-child(2)", "Семья 3,2 ГБ.jpg", "review chips", failures)
    audit(page, "review", failures)

    # Destination step, validation and a newly created Cyrillic folder.
    page.locator('button.review-change[data-edit="dest"]').click()
    page.wait_for_timeout(900)
    expect_text(page, "#flow-title", "Where to save", "destination", failures)
    audit(page, "destination", failures)
    page.locator("#folder-create").click()
    page.fill("#folder-new-name", "bad/name")
    page.locator("#folder-create-submit").click()
    expect_contains(page, "#folder-create-error", "The name cannot contain", "destination validation", failures)
    page.fill("#folder-new-name", "Настройки")
    page.locator("#folder-create-submit").click()
    page.wait_for_timeout(900)
    expect_contains(page, "#folder-path", "Настройки", "destination path", failures)
    audit(page, "destination created folder", failures)
    page.locator("#folder-up").click()
    page.wait_for_timeout(700)
    expect_text(page, '#flow-dest-body .folder-row-name[title="/downloads/New/Настройки"]', "Настройки", "destination list", failures)
    audit(page, "destination list", failures)
    page.close()

    # Only individual files.
    page = browser.new_page(viewport=VIEWPORT)
    open_preview(page, base, "/preview.html?shot=select&freeze=1&lang=en")
    page.locator("#flow-start").click()
    page.locator("#flow-source-tree .folder-files-toggle").first.click()
    page.locator("#flow-source-tree .file-check[data-file]").first.check(force=True)
    page.locator("#folder-choose").click()
    page.wait_for_timeout(1600)
    expect_text(page, ".review-value--source", "Individual files: 1", "review files", failures)
    audit(page, "review only files", failures)
    page.close()

    # Entire disk and exclusions.
    page = browser.new_page(viewport=VIEWPORT)
    open_preview(page, base, "/preview.html?shot=select&freeze=1&lang=en")
    page.locator("#flow-start").click()
    page.locator("#select-disk").check(force=True)
    expect_text(page, "#disk-mode-label", "Entire disk", "entire disk", failures)
    page.locator("#flow-source-tree .folder-check").first.uncheck(force=True)
    page.wait_for_timeout(400)
    expect_text(page, "#disk-mode-label", "Entire disk with exclusions", "entire disk", failures)
    audit(page, "entire disk", failures)
    page.locator("#folder-choose").click()
    page.wait_for_timeout(1600)
    expect_contains(page, ".review-value--source", "Entire disk except", "review entire disk", failures)
    audit(page, "review entire disk", failures)
    page.close()

    # Explicit skip attribute and selectors on a synthetic DOM fixture.
    page = browser.new_page(viewport=VIEWPORT)
    open_preview(page, base, "/preview.html?shot=home&freeze=1&lang=en")
    page.evaluate(
        """() => {
          const wrap = document.createElement('div');
          wrap.id = 'i18n-fixture';
          wrap.innerHTML = '<span data-i18n-skip>Настройки</span>'
            + '<span data-i18n-skip><span>Настройки вложенные</span></span>'
            + '<span class="folder-row-name" title="Семья 3,2 ГБ.jpg">Семья 3,2 ГБ.jpg</span>'
            + '<span class="file-name">100 папок</span>'
            + '<span class="review-chip" title="100 папок">100 папок</span>'
            + '<span class="job-file-path" title="Семья 3,2 ГБ.jpg">Семья 3,2 ГБ.jpg</span>'
            + '<span id="fixture-ui">Загрузки</span>';
          document.body.append(wrap);
        }"""
    )
    page.wait_for_timeout(300)
    fixture = page.locator("#i18n-fixture").inner_text()
    for name in ("Настройки", "Семья 3,2 ГБ.jpg", "100 папок", "Настройки вложенные"):
        if name not in fixture:
            failures.append(f"fixture: user data {name!r} was changed: {fixture!r}")
    expect_text(page, "#fixture-ui", "Downloads", "fixture", failures)
    audit(page, "skip fixture", failures)
    page.close()

    # Default Russian mode must stay Russian.
    page = browser.new_page(viewport=VIEWPORT)
    page.goto(base + "/preview.html?shot=home&freeze=1", wait_until="networkidle")
    page.evaluate("() => localStorage.clear()")
    page.reload(wait_until="networkidle")
    page.wait_for_function("() => !document.querySelector('#boot-view') || document.querySelector('#boot-view').hidden")
    expect_text(page, "#flow-start", "Скачать", "default ru", failures)
    lang = page.evaluate("() => document.documentElement.lang")
    if lang != "ru":
        failures.append(f"default ru: document.lang={lang!r}")
    if page.evaluate("() => document.documentElement.hasAttribute('data-i18n-ready')"):
        failures.append("default ru: i18n layer must not run")
    if "Фотографии" not in page.locator("#job-list").inner_text():
        failures.append("default ru: demo data is not Russian")
    print("OK   default ru")
    page.close()

    # Explicit ?lang=en is a one-off choice: switching to Russian persists the
    # selection, drops the query and reloads the demo data in Russian too.
    page = browser.new_page(viewport=VIEWPORT)
    open_preview(page, base, "/preview.html?shot=home&freeze=1&lang=en")
    page.locator("#account-chip").click()
    page.locator('#account-dialog [data-lang-value="ru"]').click()
    page.wait_for_function("() => document.documentElement.lang === 'ru'")
    if "lang=" in page.url:
        failures.append(f"language switch: ?lang= survived reload: {page.url}")
    expect_text(page, "#flow-start", "Скачать", "language switch", failures)
    expect_contains(page, "#job-list", "Фотографии", "language switch", failures)
    print("OK   language switch")
    page.close()

    return failures


def main() -> int:
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--chromium", type=Path, default=CHROMIUM)
    args = parser.parse_args()

    httpd, base = serve(ROOT)
    try:
        with sync_playwright() as p:
            launch_kwargs = {"headless": True}
            if args.chromium.exists():
                launch_kwargs["executable_path"] = str(args.chromium)
            browser = p.chromium.launch(**launch_kwargs)
            try:
                failures = run(browser, base)
            finally:
                browser.close()
    finally:
        httpd.shutdown()
        httpd.server_close()

    if failures:
        print("\nFAILURES:", file=sys.stderr)
        for item in failures:
            print(" -", item, file=sys.stderr)
        return 1
    print("\nEnglish UI coverage OK")
    return 0


if __name__ == "__main__":
    raise SystemExit(main())
