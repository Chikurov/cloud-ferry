'use strict';

/* Визуальная часть входа: два способа, QR-настройка и поля. Логика
   (запросы, таймеры, создание аккаунта) остаётся в app.js. */

/* --- setup wizard --------------------------------------------------------- */

/* Два способа входа видны сразу, без дополнительного уровня навигации. */
const SETUP_METHODS = {
  yandex: 'Яндекс ID (QR)',
  webdav: 'Логин и пароль',
};

const YANDEX_DEVICE_URL = 'https://oauth.yandex.ru/device';
/* Требование макета: проверяем подтверждение каждые 5 секунд. */
const YANDEX_POLL_MS = 5000;
const YANDEX_ACCOUNT_NAME = 'Яндекс Диск';

function setupFieldValue(name) {
  return escapeHtml(wizard.fields[name] || '');
}

function availableMethods() {
  return ['yandex', 'webdav'];
}

function methodSwitch() {
  const options = availableMethods().map((method) => {
    const active = wizard.method === method;
    return `<button class="segmented-option method-option" type="button" role="radio" id="method-${method}" data-method="${method}" aria-checked="${active ? 'true' : 'false'}" tabindex="${active ? '0' : '-1'}">${escapeHtml(SETUP_METHODS[method])}</button>`;
  }).join('');
  return `<div class="segmented method-switch" role="radiogroup" aria-label="Способ входа">${options}</div>`;
}

function loginFields() {
  return `
    <form class="setup-form" id="setup-form" novalidate autocomplete="on">
      <div class="control">
        <label class="control-label" for="f-user">Логин</label>
        <input id="f-user" name="username" type="text" autocomplete="username" inputmode="text" spellcheck="false" autocapitalize="none" autocorrect="off" placeholder="Без @yandex.ru" value="${setupFieldValue('user')}">
      </div>
      <div class="control">
        <label class="control-label" for="f-pass">Пароль приложения</label>
        <div class="field-with-action">
          <input id="f-pass" name="password" type="password" autocomplete="current-password" inputmode="text" spellcheck="false" autocapitalize="none" autocorrect="off" value="${setupFieldValue('pass')}">
          <button class="field-action" type="button" id="f-pass-toggle" aria-label="Показать пароль" aria-pressed="false" title="Показать пароль">${icon('eye')}</button>
        </div>
      </div>
      <p class="webdav-help"><span>Нужна подписка Яндекс 360</span><span aria-hidden="true">·</span><a href="https://id.yandex.ru/security/app-passwords" target="_blank" rel="noreferrer">Создать пароль ↗</a></p>
      <button class="sr-only" type="submit" tabindex="-1" aria-hidden="true">Подключиться</button>
    </form>`;
}

/* --- вход через Яндекс: код подтверждения -------------------------------- */

function formatUserCode(value) {
  return String(value || '').trim();
}

function formatCountdown(seconds) {
  const total = Math.max(0, Math.ceil(Number(seconds) || 0));
  const minutes = Math.floor(total / 60);
  return `${String(minutes).padStart(2, '0')}:${String(total % 60).padStart(2, '0')}`;
}

/* Ссылку подтверждения сервер отдаёт сам; в href пускаем только http(s). */
function safeHttpUrl(value, fallback) {
  const raw = String(value || '').trim();
  if (/^https?:\/\/[^\s]+$/i.test(raw)) return raw;
  return fallback;
}

function yandexIdleFields() {
  if (yandexAuth.available === true) {
    return `
      <div class="yandex-intro" id="yandex-intro">
        <p class="note" id="yandex-note">QR-код создаётся автоматически. Отсканируйте его телефоном и подтвердите доступ; код действует 10 минут.</p>
        <button class="btn btn--primary" type="button" id="yandex-start">Войти через Яндекс</button>
        ${yandexAuth.managed ? '' : '<button class="btn btn--link" type="button" id="yandex-setup-reset">Изменить настройки QR</button>'}
      </div>`;
  }
  return `
    <div class="yandex-intro" id="yandex-intro">
      <div class="setup-step">
        <div class="setup-step-title">1. Создайте приложение</div>
        <p class="note">Откройте <a href="https://oauth.yandex.ru/client/new" target="_blank" rel="noreferrer">oauth.yandex.ru/client/new ↗</a> и укажите доступ</p>
        <div class="scope-row"><code class="scope">cloud_api:disk.read</code><button class="scope-copy" type="button" id="copy-client-scope" aria-label="Скопировать cloud_api:disk.read" title="Скопировать доступ">${icon('copy')}</button></div>
      </div>
      <div class="setup-step">
        <div class="setup-step-title">2. Скопируйте ID и секрет</div>
        <div class="control">
          <label class="control-label" for="f-client">ID приложения</label>
          <input id="f-client" name="clientId" type="text" autocomplete="off" spellcheck="false" autocapitalize="none" autocorrect="off" value="${setupFieldValue('clientID')}">
        </div>
        <div class="control">
          <label class="control-label" for="f-secret">Секрет приложения</label>
          <input id="f-secret" name="clientSecret" type="password" autocomplete="off" value="${setupFieldValue('clientSecret')}">
        </div>
      </div>
    </div>`;
}

function yandexWaitingFields() {
  const code = formatUserCode(yandexAuth.userCode);
  const url = safeHttpUrl(yandexAuth.verificationUrl, YANDEX_DEVICE_URL);
  return `
    <div class="yandex-panel" id="yandex-panel">
      <div class="yandex-qr" id="yandex-qr" aria-label="QR-код для входа через Яндекс"></div>
      <p class="yandex-qr-hint">Наведите камеру телефона на QR-код или откройте страницу Яндекса вручную.</p>
      <p class="control-label" id="yandex-code-label">Код для входа</p>
      <div class="code-row">
        <p class="yandex-code" id="yandex-code" tabindex="-1" aria-labelledby="yandex-code-label">${escapeHtml(code)}</p>
        <button type="button" class="btn btn--quiet btn--icon" id="copy-device-code" aria-label="Скопировать код" title="Скопировать код">${icon('copy')}</button>
      </div>
      <p class="yandex-hint">Введите код без дефиса. Откройте <a href="${escapeHtml(url)}" target="_blank" rel="noreferrer">${escapeHtml(url)}</a>.</p>
      <p class="yandex-timer" id="yandex-timer">Код действует <span id="yandex-timer-value">${formatCountdown(yandexAuth.remaining)}</span></p>
      <p class="yandex-state" id="yandex-state" role="status" aria-live="polite"><span class="yandex-pulse" aria-hidden="true"></span><span id="yandex-state-text"></span></p>
      <button class="btn btn--secondary" type="button" id="yandex-cancel">Отменить</button>
    </div>`;
}

function yandexFailureFields() {
  const expired = yandexAuth.status === 'expired';
  const title = expired ? 'Код истёк' : (yandexAuth.message || 'Не удалось войти через Яндекс. Попробуйте ещё раз.');
  const retry = yandexAuth.retryLabel || (yandexAuth.hasCode ? 'Получить новый код' : 'Получить код');
  return `
    <div class="yandex-panel yandex-panel--error" id="yandex-panel">
      <p class="yandex-state yandex-state--error" id="yandex-state" role="status" aria-live="polite">${icon('warning')}<span id="yandex-state-text"></span></p>
      <p class="note">Можно выбрать другой способ входа.</p>
      <button class="btn btn--primary" type="button" id="yandex-retry">${escapeHtml(retry)}</button>
      ${yandexAuth.managed ? '' : '<button class="btn btn--link" type="button" id="yandex-setup-reset">Изменить настройки QR</button>'}
    </div>`;
}

function yandexFields() {
  if (yandexAuth.status === 'waiting') return yandexWaitingFields();
  if (yandexAuth.status === 'error' || yandexAuth.status === 'expired') return yandexFailureFields();
  return yandexIdleFields();
}

/* Текст собственного live-региона способа: он создан пустым, поэтому любое
   последующее изменение гарантированно озвучивается. */
function yandexLiveText() {
  if (wizard.method !== 'yandex') return '';
  if (yandexAuth.status === 'waiting') return 'Ждём подтверждение…';
  if (yandexAuth.status === 'expired') return 'Код истёк';
  if (yandexAuth.status === 'error') return yandexAuth.message || 'Не удалось войти через Яндекс. Попробуйте ещё раз.';
  return '';
}

function syncYandexLive() {
  const node = document.getElementById('yandex-state-text');
  if (!node) return;
  const text = yandexLiveText();
  if (text) node.textContent = text;
}

function setYandexLive(text) {
  const node = document.getElementById('yandex-state-text');
  if (node && text) node.textContent = text;
}

function focusYandexRetry() {
  const retry = document.getElementById('yandex-retry');
  if (retry) retry.focus({ preventScroll: true });
}

function methodFields() {
  return wizard.method === 'yandex' ? yandexFields() : loginFields();
}

function setupStepBody() {
  return `
      <h1 class="setup-title title-page" id="setup-title" tabindex="-1">Вход</h1>
      ${methodSwitch()}
      <div class="setup-fields" id="setup-fields">${methodFields()}</div>`;
}


function paintYandexQR() {
  const node = document.getElementById('yandex-qr');
  if (!node) return;
  const url = safeHttpUrl(yandexAuth.verificationUrl, '');
  if (!url || !window.CloudFerryQR) {
    node.hidden = true;
    return;
  }
  try {
    node.innerHTML = window.CloudFerryQR.svg(url, { size: 188 });
    node.hidden = false;
  } catch {
    // A longer verification URL is still usable as a plain link below.
    node.hidden = true;
  }
}

