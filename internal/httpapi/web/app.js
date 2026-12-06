'use strict';

const $ = (selector) => document.querySelector(selector);
const $$ = (selector) => Array.from(document.querySelectorAll(selector));

/* --- vocabulary ----------------------------------------------------------- */

/* Job statuses: one label per state, no synonyms. */
const JOB_STATUS = {
  queued: ['В очереди', 'status-pill--queued'],
  running: ['Идёт скачивание', 'status-pill--running'],
  stopping: ['Останавливаем…', 'status-pill--running'],
  verifying: ['Проверяем файлы', 'status-pill--running'],
  done: ['Готово', 'status-pill--ok'],
  partial: ['Завершено с пропусками', 'status-pill--paused'],
  failed: ['Не удалось', 'status-pill--failed'],
  interrupted: ['Пауза', 'status-pill--paused'],
  canceled: ['Пауза', 'status-pill--paused'],
};
const ACTIVE_STATUSES = ['running', 'stopping', 'verifying', 'queued'];
const PAUSED_STATUSES = ['failed', 'interrupted', 'canceled', 'partial'];
const KNOWN_JOB_STATUSES = new Set(Object.keys(JOB_STATUS));

/* One icon set: 24 grid, stroke 1.6, round caps, currentColor. */
const ICON_PATHS = {
  cloud: '<path d="M7.2 18a4.2 4.2 0 0 1-.4-8.38A5.6 5.6 0 0 1 17.6 10.6 3.7 3.7 0 0 1 17 18H7.2Z"/>',
  transfer: '<path d="M12 4v10m0 0-3.6-3.6M12 14l3.6-3.6"/><path d="M5 19h14"/>',
  pause: '<path d="M9 7v10M15 7v10"/>',
  resume: '<path d="M9.5 6.6v10.8L18.6 12 9.5 6.6Z"/>',
  check: '<path d="m5.5 12.5 4.2 4.2 8.8-9.4"/>',
  warning: '<path d="M10.4 5.4 3.6 17.2A1.9 1.9 0 0 0 5.25 20h13.5a1.9 1.9 0 0 0 1.65-2.8L13.6 5.4a1.85 1.85 0 0 0-3.2 0Z"/><path d="M12 9.6v4M12 16.6h.01"/>',
  close: '<path d="m6.5 6.5 11 11m0-11-11 11"/>',
  clock: '<circle cx="12" cy="12" r="8.2"/><path d="M12 7.6V12l2.8 1.7"/>',
  key: '<circle cx="8" cy="12" r="3.4"/><path d="M11.4 12H20m-3 0v3m-3-3v2"/>',
  eye: '<path d="M2.8 12S6.3 6.4 12 6.4 21.2 12 21.2 12 17.7 17.6 12 17.6 2.8 12 2.8 12Z"/><circle cx="12" cy="12" r="2.6"/>',
  eyeOff: '<path d="m4 4 16 16"/><path d="M9.9 6.7A10.7 10.7 0 0 1 12 6.4c5.7 0 9.2 5.6 9.2 5.6a15.6 15.6 0 0 1-3.2 3.4M6.5 8.5A15 15 0 0 0 2.8 12s3.5 5.6 9.2 5.6c1.2 0 2.3-.3 3.3-.7"/>',
  code: '<path d="m9 8-4 4 4 4m6-8 4 4-4 4"/>',
  plus: '<path d="M12 5v14M5 12h14"/>',
  folder: '<path d="M4 7a2 2 0 0 1 2-2h3.6l2 2H18a2 2 0 0 1 2 2v7a2 2 0 0 1-2 2H6a2 2 0 0 1-2-2V7Z"/>',
  storage: '<path d="M4 8c0-1.66 3.58-3 8-3s8 1.34 8 3-3.58 3-8 3-8-1.34-8-3Z"/><path d="M4 8v8c0 1.66 3.58 3 8 3s8-1.34 8-3V8"/>',
  chevron: '<path d="m6 9 6 6 6-6"/>',
  chevronUp: '<path d="m6 15 6-6 6 6"/>',
  copy: '<rect x="9" y="9" width="10" height="10" rx="2"/><path d="M15 9V6.8A1.8 1.8 0 0 0 13.2 5H6.8A1.8 1.8 0 0 0 5 6.8v6.4A1.8 1.8 0 0 0 6.8 15H9"/>',
  file: '<path d="M7 3.5h7l4.5 4.5V20a1 1 0 0 1-1 1H7a1 1 0 0 1-1-1V4.5a1 1 0 0 1 1-1Z"/><path d="M14 3.5V8.5h5"/>',
};

function icon(name, extraClass = '') {
  const path = ICON_PATHS[name] || '';
  return `<svg class="icon${extraClass ? ` ${extraClass}` : ''}" aria-hidden="true" focusable="false" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="1.6" stroke-linecap="round" stroke-linejoin="round">${path}</svg>`;
}

/* --- state ---------------------------------------------------------------- */

let state = { accounts: [], jobs: [], downloads: '/downloads', roots: [] };
/* Логин аккаунта, который знает UI: backend может не отдавать login у старых
   подключений, поэтому запоминаем его после подключения или probe. */
const accountLogins = new Map();
let system = { roots: [] };
let wizard = {
  method: 'webdav',
  accountID: '',
  login: '',
  fields: {},
  methodTouched: false,
};
let homeMode = '';
let dismissedJobs = new Set();
try {
  const saved = JSON.parse(localStorage.getItem('cloud-ferry.dismissed-jobs') || '[]');
  if (Array.isArray(saved)) dismissedJobs = new Set(saved.filter(id => typeof id === 'string'));
} catch { /* Хранилище браузера может быть недоступно. */ }

let lastStatuses = null;
let suppressed = new Map();
let offlineShown = false;
/* Возвращать ли фокус на чип после закрытия панели аккаунта: при переходе
   в мастер или в диалог выхода фокус ведёт уже другое действие. */
let accountFocusRestore = true;
let probeBusy = false;
let cloudUsage = null;
let cloudBusy = false;
let lastCloudAttempt = 0;
let exitBusy = false;
let setupBusy = false;
let validateHintTimer = null;
/* Вход через Яндекс (device flow): сервер сам обменивает код подтверждения
   на токен и создаёт аккаунт. UI показывает код, ждёт подтверждение и
   переходит к выбору папки, не создавая аккаунт повторно. */
let yandexAvailable = null; /* последний ответ GET /api/oauth/yandex/status */
let yandexAuth = {
  available: null,      /* null — способ ещё проверяем, false — не показывать */
  managed: false,       /* ключи заданы в окружении сервера */
  status: 'idle',       /* idle | starting | waiting | error | expired | done */
  flowId: '',
  userCode: '',
  verificationUrl: 'https://oauth.yandex.ru/device',
  expiresAt: 0,
  remaining: 0,
  message: '',
  retryLabel: 'Получить код',
  hasCode: false,
  statusSeq: 0,
  pollSeq: 0,
  pollInFlight: false,
  pollTimer: null,
  tickTimer: null,
};
const jobActionBusy = new Set();
const jobFilesCache = new Map();
/* Задачи, которые пользователь продолжил в этой сессии: в очереди карточка
   говорит «Продолжаем…», а не «Начинается». */
const resumedJobs = new Set();
/* Нижняя граница показанного процента: между опросами полоса не откатывается
   назад, «замирание» допустимо. */
const jobPercentFloor = new Map();
let focusStartAfterRender = false;
/* Одна сессия диалога «Новое скачивание».
   Шаги переключают context, но накопленные узлы дерева, раскрытые ветки,
   выбор и прокрутка живут в этой же сессии: «Назад» возвращает состояние. */
let folder = {
  context: 'flow-dest', /* flow-dest | flow-source | flow-review */
  target: 'server', /* server | cloud */
  path: '',
  parent: null,
  roots: [],
  entries: [],
  free: null,
  total: null,
  writable: true,
  loading: false,
  error: null,
  opener: null,
  createOpen: false,
  createBusy: false,
  createUnavailable: false,
  createError: '',
  /* Шаг 2: папки и отдельные файлы выбираются независимо. */
  all: false,
  showExisting: true,
  expanded: new Set(),
  nodes: new Map(),
  selected: [],
  selectedFiles: [],
  /* Сообщение о лимите/ошибке выбора живёт в футере над кнопками. */
  alert: '',
  treeScroll: 0,
  /* Панель файлов: path открытой папки и её кэш на время диалога. */
  filePanelPath: '',
  files: new Map(),
  filesInflight: new Map(),
  /* Уже скачанные: по одному ответу на видимый уровень. */
  existingPending: new Set(),
  existingFailed: new Set(),
  existingError: '',
  existingDest: '',
  finished: false,
};
/* Создание папок появляется вместе с POST /api/fs/dirs. Если сервер этой
   ручки не знает (404/405), кнопку убираем до перезагрузки страницы. */
let folderCreateUnavailable = false;
/* GET /api/accounts/{id}/files появился позже пикера: если сервер ответил
   404/405, кнопки «Показать файлы» убираем и оставляем прежний пикер. */
let cloudFilesUnavailable = false;
let folderToken = 0;

/* «Новое скачивание»: один диалог и один черновик на три шага.
   flowSourceAll — режим «Весь диск»; cloudSelection — выбранные корни папок
   (до 20), cloudFileSelection — отдельные файлы (до 100); flowDest —
   подтверждённая папка на сервере. Выбор хранится в черновике, а не в DOM,
   поэтому переживает ошибки, переходы и повторную отрисовку. */
const MAX_SOURCE_FOLDERS = 20;
const MAX_SOURCE_FILES = 100;

let excludedFolders = [];
let flowSourceAll = false;
let flowShowExisting = true;
let flowDest = '';
let flowBusy = false;
let flowLaunchAbort = null;
let flowOpener = null;
/* 'dest' | 'source' — шаг открыт по «Изменить» из проверки и возвращает
   обратно, не пересобирая сценарий с первого шага. */
let flowEditing = '';
/* После успешного запуска фокус уходит в «Сейчас», а не на кнопку входа:
   close-событие диалога не должно перебить этот переход. */
let flowFocusNow = false;
let cloudSelection = [];
let cloudFileSelection = [];
let cloudSelectionAccount = '';
/* Оценка объёма: ключ = аккаунт + источник + назначение + режим. Повторные
   параллельные вызовы одного ключа дедуплицируются, устаревшие ответы
   отбрасываются по seq/ключу. */
let flowPreflight = {
  key: '', status: 'idle', data: null, error: null, seq: 0, controller: null,
  startedAt: 0,
};
/* Ключ идемпотентности одной попытки запуска. Он привязан к выбору
   (account/source/dest) и переживает потерю ответа и повторное нажатие
   «Скачать», чтобы сервер вернул уже созданную задачу, а не начал вторую.
   Новый ключ — при другом выборе, после успешного старта или сброса по 409. */
let flowLaunchToken = '';
let flowLaunchKey = '';

/* Уже скачанные: ответы POST /api/jobs/existing кэшируются по паре
   (destPath, path), поэтому раскрытие и повторная отрисовка уровня не
   повторяют запросы. Ручка необязательная: на 404/405 фильтр тихо
   выключается, а 400/403/500 показываются строкой с «Повторить». */
const EXISTING_BATCH = 20;
let existingUnavailable = false;
let existingNoticeShown = false;
let existingCache = new Map();
let existingCacheScope = '';

function folderWord(count) {
  const mod10 = count % 10;
  const mod100 = count % 100;
  if (mod10 === 1 && mod100 !== 11) return 'папка';
  if (mod10 >= 2 && mod10 <= 4 && (mod100 < 12 || mod100 > 14)) return 'папки';
  return 'папок';
}

function pluralFolders(count) {
  return `${count}\u00A0${folderWord(count)}`;
}

const FILE_COUNT_FORMAT = new Intl.NumberFormat('ru-RU');

function fileWord(count) {
  const mod10 = count % 10;
  const mod100 = count % 100;
  if (mod10 === 1 && mod100 !== 11) return 'файл';
  if (mod10 >= 2 && mod10 <= 4 && (mod100 < 12 || mod100 > 14)) return 'файла';
  return 'файлов';
}

/* «12 483 файла»: число с разрядами и правильное склонение. */
function formatFiles(count) {
  const value = Math.max(0, Number(count) || 0);
  return `${FILE_COUNT_FORMAT.format(value)}\u00A0${fileWord(value)}`;
}

/* --- helpers -------------------------------------------------------------- */

/* Таймаут на каждый запрос: зависший fetch иначе навсегда оставляет кнопку
   в busy, а опрос — в одном незавершённом тике. Значения — по реальному
   времени серверной операции: лёгкие чтения быстрые, probe/validate идут в
   Яндекс и ждут до 90 с. */
const API_TIMEOUT = {
  read: 15000,
  folders: 30000,
  mutate: 60000,
  external: 90000,
  /* POST /api/preflight перебирает дерево в облаке: сервер отводит ему до
     10 минут, поэтому таймаут клиента не должен обрывать подсчёт раньше. */
  preflight: 600000,
};
const API_TIMEOUT_DEFAULT = 30000;

function abortWithTimeout(timeout) {
  if (typeof AbortSignal !== 'undefined' && typeof AbortSignal.timeout === 'function') {
    return { signal: AbortSignal.timeout(timeout), cleanup: () => {} };
  }
  /* Фолбэк для браузеров без AbortSignal.timeout. */
  const controller = new AbortController();
  const timer = setTimeout(() => controller.abort(), timeout);
  return { signal: controller.signal, cleanup: () => clearTimeout(timer) };
}

function apiTimeoutError() {
  return Object.assign(new Error('Сервер не ответил. Попробуйте ещё раз.'), {
    kind: 'timeout', status: 0,
  });
}

function apiNetworkError(cause) {
  return Object.assign(new Error('Сервер не отвечает. Проверьте связь и повторите.'), {
    kind: 'network', status: 0, cause,
  });
}

async function api(path, options = {}) {
  const { timeout = API_TIMEOUT_DEFAULT, signal: callerSignal, meta = false, ...rest } = options || {};
  const timed = abortWithTimeout(Number(timeout) > 0 ? timeout : API_TIMEOUT_DEFAULT);
  const signal = callerSignal && typeof AbortSignal !== 'undefined' && typeof AbortSignal.any === 'function'
    ? AbortSignal.any([callerSignal, timed.signal])
    : timed.signal;
  let response;
  let text = '';
  try {
    response = await fetch(path, {
      headers: { 'Content-Type': 'application/json', Accept: 'application/json' },
      ...rest,
      signal,
    });
    text = await response.text();
  } catch (cause) {
    if (callerSignal && callerSignal.aborted) {
      throw Object.assign(new Error('Запрос отменён.'), { kind: 'aborted', status: 0 });
    }
    if (cause && (cause.name === 'TimeoutError' || cause.name === 'AbortError')) throw apiTimeoutError();
    throw apiNetworkError(cause);
  } finally {
    timed.cleanup();
  }
  let data = null;
  try { data = text ? JSON.parse(text) : null; } catch { data = { error: text }; }
  if (!response.ok) {
    const serverText = data && (data.error || data.message);
    const error = new Error(typeof serverText === 'string' && serverText ? serverText : `HTTP ${response.status}`);
    error.status = response.status;
    error.path = path;
    error.data = data;
    error.field = String((data && (data.field || data.param)) || '');
    throw error;
  }
  /* meta нужен запуску: 200 + Idempotent-Replay — это повтор, а не новый
     старт. Остальные вызовы по-прежнему получают только тело ответа. */
  if (meta) return { data, status: response.status, headers: response.headers };
  return data;
}

/* Один вежливый live-region для статусов: пилюли и шаги не объявляют себя сами.
   Это единственный канал голосовых уведомлений — у тостов нет live-роли,
   поэтому событие не объявляется дважды. */
function dialogOpen() {
  return !!document.querySelector('dialog[open]');
}

/* #live и #toasts лежат вне <dialog>. Пока открыт модальный диалог, остальная
   страница inert, поэтому сообщения копим и отдаём после закрытия. */
let deferredAnnouncements = [];
const MAX_DEFERRED_ANNOUNCEMENTS = 2;

function translateTemplate(template, values) {
  const api = window.CloudFerryI18n;
  if (api && typeof api.format === 'function') return api.format(template, values);
  return values ? String(template).replace(/\{([A-Za-z0-9_]+)\}/g, (match, key) =>
    Object.prototype.hasOwnProperty.call(values, key) ? String(values[key]) : match) : String(template || '');
}

function translateSourceLabel(value) {
  return /^(Папок:|Отдельных файлов:|Весь диск)/.test(value) ? translateText(value) : value;
}

function jobToastUserData(job) {
  // jobSourceLabel is a UI counter ("Folders: 1"), not user data. Only the
  // destination path must be protected from translation.
  return [displayPath(job.dest)];
}

function translateText(value) {
  const api = window.CloudFerryI18n;
  return api && typeof api.translate === 'function' ? api.translate(String(value || '')) : String(value || '');
}

function translateWithData(value, data) {
  const api = window.CloudFerryI18n;
  if (api && typeof api.translateWithData === 'function') return api.translateWithData(value, data);
  return String(value || '');
}

function announce(text, values) {
  const value = String(values ? translateTemplate(text, values) : translateTemplate(text)).trim();
  if (!value) return;
  if (dialogOpen()) {
    deferredAnnouncements.push(value);
    if (deferredAnnouncements.length > MAX_DEFERRED_ANNOUNCEMENTS) deferredAnnouncements.shift();
    return;
  }
  const live = $('#live');
  if (!live) return;
  live.textContent = value;
}

function flushDeferredAnnouncements() {
  if (!deferredAnnouncements.length || dialogOpen()) return;
  const live = $('#live');
  const text = deferredAnnouncements.join('. ');
  deferredAnnouncements = [];
  if (live) live.textContent = text;
}

const escapeHtml = (value) => String(value ?? '').replace(/[&<>"']/g, (c) => (
  { '&': '&amp;', '<': '&lt;', '>': '&gt;', '"': '&quot;', "'": '&#39;' }[c]
));
const cssEscape = (value) => (window.CSS && CSS.escape ? CSS.escape(String(value)) : String(value).replace(/["\\]/g, '\\$&'));

function humanBytes(value) {
  let n = Number(value) || 0;
  const units = ['Б', 'КБ', 'МБ', 'ГБ', 'ТБ'];
  let i = 0;
  while (n >= 1024 && i < units.length - 1) { n /= 1024; i += 1; }
  const number = n.toFixed(i === 0 ? 0 : 1).replace('.', ',').replace(/,0$/, '');
  return `${number}\u00A0${units[i]}`;
}
function humanEta(seconds) {
  seconds = Number(seconds) || 0;
  if (seconds <= 0) return '';
  const h = Math.floor(seconds / 3600);
  const m = Math.floor((seconds % 3600) / 60);
  /* «1 ч 0 мин» не показываем: минуты только когда они есть. */
  if (h > 0) return m > 0 ? `${h}\u00A0ч ${m}\u00A0мин` : `${h}\u00A0ч`;
  return m > 0 ? `${m}\u00A0мин` : `${Math.max(1, Math.round(seconds))}\u00A0с`;
}
const WHEN_FORMAT = new Intl.DateTimeFormat('ru-RU', {
  day: 'numeric', month: 'long', hour: '2-digit', minute: '2-digit',
});
function formatWhen(value) {
  if (!value) return '';
  const date = new Date(value);
  if (Number.isNaN(date.getTime()) || date.getFullYear() < 2000) return '';
  const parts = WHEN_FORMAT.formatToParts(date);
  const pick = (type) => (parts.find((part) => part.type === type) || {}).value || '';
  const day = pick('day');
  const month = pick('month');
  const hour = pick('hour');
  const minute = pick('minute');
  if (!day || !month) return '';
  return `${day}\u00A0${month}${hour ? `, ${hour}:${minute}` : ''}`;
}
const cloudApiPath = (value) => String(value ?? '').replace(/^\/+|\/+$/g, '');
/* Только отображение: API хранит свой формат, интерфейс всегда показывает «/». */
const displayPath = (value) => String(value ?? '').replace(/\\/g, '/');
const displayCloudPath = (value) => {
  const path = cloudApiPath(displayPath(value));
  return path ? `/${path}` : '';
};
const shortPath = (path) => {
  const parts = String(path || '').split('/').filter(Boolean);
  return parts.length ? parts[parts.length - 1] : '';
};
let selectedAccountID = '';
try { selectedAccountID = localStorage.getItem('cloud-ferry.active-account') || ''; } catch {}

function currentAccount() {
  return state.accounts.find(account => account.id === selectedAccountID) || state.accounts.at(-1) || null;
}

function activateAccount(id) {
  selectedAccountID = id;
  try { localStorage.setItem('cloud-ferry.active-account', id); } catch {}
  cancelPreflight();
  resetFlowDraft();
  lastCloudAttempt = 0;
}

const statusOf = (job) => JOB_STATUS[job.status] || [job.status, ''];

/* Логин — из ответа API, иначе из того, что UI запомнил при подключении/probe.
   Пустая строка значит «неизвестно»: чип остаётся нейтральным. */
function accountLogin(account) {
  if (!account) return '';
  const known = accountLogins.get(account.id) || '';
  const raw = account.login || account.user || account.username || known || '';
  return String(raw).trim();
}

function accountLabel(account) {
  if (!account) return '';
  return accountLogin(account) || account.name || 'Яндекс Диск';
}

/* Понятный текст ошибки: коды важнее технического тела ответа. HTML от
   gateway, длинные тела и «Failed to fetch» в интерфейс не попадают. */
const ERROR_TEXT = {
  network: 'Сервер не отвечает. Проверьте связь и повторите.',
  timeout: 'Сервер не ответил. Попробуйте ещё раз.',
  auth: 'Нужно войти заново. Откройте подключение и повторите вход.',
  conflict: 'Действие сейчас невозможно. Завершите текущую операцию и повторите.',
  rateLimit: 'Слишком много запросов, повторите позже.',
  server: 'Сервис недоступен. Повторите позже.',
  noSpace: 'В папке назначения не хватает свободного места. Освободите место или выберите другую папку.',
  notFound: 'Не найдено. Возможно, данные уже изменились.',
  generic: 'Не удалось выполнить запрос. Попробуйте ещё раз.',
};
const ERROR_TEXT_MAX = 240;

function clearServerText(value) {
  let text = String(value == null ? '' : value);
  if (!text) return '';
  if (/<[^>]*>/.test(text)) {
    /* HTML-тело (часто страница gateway) превращаем в плоский текст. */
    text = text
      .replace(/<script[\s\S]*?<\/script>/gi, ' ')
      .replace(/<style[\s\S]*?<\/style>/gi, ' ')
      .replace(/<[^>]*>/g, ' ');
  }
  text = text
    .replace(/&(?:amp|lt|gt|quot|#39|#x27|nbsp);/gi, ' ')
    .replace(/[\u0000-\u0008\u000B\u000C\u000E-\u001F\u007F]/g, '')
    .replace(/\s+/g, ' ')
    .trim();
  if (!text) return '';
  if (/^(failed to fetch|load failed|networkerror|typeerror|fetch failed)$/i.test(text)) return '';
  if (text.length > ERROR_TEXT_MAX) text = `${text.slice(0, ERROR_TEXT_MAX).trimEnd()}…`;
  return text;
}

/* 403 от папок на сервере — про путь, а не про вход в облако: сервер отвечает
   «в эту папку сохранять нельзя» или «папка ведёт за пределы доступной».
   Такое сообщение надо показать как есть, иначе интерфейс отправит человека
   заново входить в Диск. Остальные 401/403 — про доступ к облаку. */
function localFolderRequest(error) {
  const requestPath = String((error && error.path) || '');
  return requestPath.startsWith('/api/fs/') || requestPath.startsWith('/api/jobs/existing');
}

function friendlyError(error) {
  if (!error) return ERROR_TEXT.generic;
  if (typeof error === 'string') return clearServerText(error) || ERROR_TEXT.generic;
  if (error.kind === 'network') return ERROR_TEXT.network;
  if (error.kind === 'timeout') return ERROR_TEXT.timeout;
  const status = Number(error.status) || 0;
  const message = clearServerText(error.message);
  const genericStatus = !message || /^HTTP \d+$/.test(message);
  if ((status === 401 || status === 403) && localFolderRequest(error) && message) return message;
  if (status === 401 || status === 403) return ERROR_TEXT.auth;
  if (status === 429) return ERROR_TEXT.rateLimit;
  if (status === 507) return message || ERROR_TEXT.noSpace;
  if (status === 503 && message) return message;
  if (status >= 500) return ERROR_TEXT.server;
  if (status === 409) return genericStatus ? ERROR_TEXT.conflict : message;
  if (status === 404) return genericStatus ? ERROR_TEXT.notFound : message;
  if (status === 0) return message || ERROR_TEXT.network;
  return genericStatus ? ERROR_TEXT.generic : message;
}

/* Текст сервера для объяснения причины (без подмены generic-статусом). */
function serverMessage(error) {
  return clearServerText(error && error.message) || friendlyError(error);
}

/* busy не через disabled: disabled у сфокусированной кнопки уводит фокус на
   body и после ошибки его никто не возвращает. aria-disabled + guards в
   обработчиках сохраняют фокус, а CSS рисует неактивное состояние. */
function setBusy(button, busy) {
  if (!button || !button.setAttribute) return;
  button.setAttribute('aria-busy', busy ? 'true' : 'false');
  if (busy) button.setAttribute('aria-disabled', 'true');
  else button.removeAttribute('aria-disabled');
}

function isBusyControl(button) {
  return !!button && !!button.getAttribute && button.getAttribute('aria-disabled') === 'true';
}

/* Ошибка поля: aria-invalid + aria-describedby и текст под контролом.
   Снимается при вводе. Ошибка сервера помечает только поле из ответа. */
function fieldControlElement(target) {
  if (!target || !target.matches || !target.closest) return null;
  const selector = 'input, select, textarea, button';
  return target.matches(selector) ? target : target.closest(selector);
}

function fieldErrorNode(controlElement) {
  const control = controlElement && controlElement.closest ? controlElement.closest('.control') : null;
  if (!control) return null;
  const id = `${controlElement.id || controlElement.name || 'field'}-error`;
  let node = control.querySelector(`[data-field-error="${cssEscape(id)}"]`);
  if (!node) {
    node = document.createElement('p');
    node.className = 'control-error';
    node.id = id;
    node.dataset.fieldError = id;
    node.hidden = true;
    control.append(node);
  }
  return node;
}

/* У поля может быть собственный aria-describedby (подсказка формата). Ошибку
   добавляем к нему, а при очистке возвращаем исходный набор, не удаляя его. */
function setDescribedBy(element, extraID = '') {
  if (element.dataset.baseDescribedby === undefined) {
    element.dataset.baseDescribedby = element.getAttribute('aria-describedby') || '';
  }
  const ids = [element.dataset.baseDescribedby, extraID].filter(Boolean).join(' ').trim();
  if (ids) element.setAttribute('aria-describedby', ids);
  else element.removeAttribute('aria-describedby');
}

function setFieldError(target, message) {
  const element = fieldControlElement(target);
  if (!element) return;
  const control = element.closest('.control');
  const node = fieldErrorNode(element);
  if (control) control.classList.add('has-error');
  element.setAttribute('aria-invalid', 'true');
  if (node) {
    node.textContent = message || '';
    node.hidden = !message;
    setDescribedBy(element, message ? node.id : '');
  }
}

function clearFieldError(target) {
  const element = fieldControlElement(target);
  if (!element) return;
  const control = element.closest('.control');
  if (control) control.classList.remove('has-error');
  element.removeAttribute('aria-invalid');
  const node = control ? control.querySelector(`[data-field-error="${cssEscape(`${element.id || element.name || 'field'}-error`)}"]`) : null;
  if (node) { node.textContent = ''; node.hidden = true; }
  setDescribedBy(element, '');
}

function clearFieldErrors(scope) {
  if (!scope) return;
  for (const element of scope.querySelectorAll('.control.has-error input, .control.has-error select, .control.has-error textarea, .control.has-error button')) {
    clearFieldError(element);
  }
}

/* Имя поля из ответа сервера → конкретный контрол в форме/мастере. */
function serverFieldTarget(scope, error) {
  const field = String((error && error.field) || '').trim();
  if (!field || !scope) return null;
  const named = scope.querySelector(`[name="${cssEscape(field)}"]`);
  if (named) return named;
  const byID = document.getElementById(`f-${field}`);
  if (byID && scope.contains(byID)) return byID;
  const map = {
    user: 'f-user', login: 'f-user', password: 'f-pass', pass: 'f-pass',
  };
  const id = map[field];
  const target = id ? document.getElementById(id) : null;
  return target && scope.contains(target) ? target : null;
}

/* --- toasts --------------------------------------------------------------- */

const TOAST_ICONS = { ok: 'check', warn: 'warning', error: 'warning', info: 'cloud' };

/* Тост не объявляет себя сам (нет live-роли): голосовой канал один — announce.
   Пока открыт модальный диалог, уведомления ждут в очереди вне inert-области. */
const deferredToasts = [];
const MAX_DEFERRED_TOASTS = 8;

function queueToast(options) {
  const id = options.id || '';
  if (id) {
    const index = deferredToasts.findIndex((item) => item.id === id);
    if (index >= 0) deferredToasts.splice(index, 1);
  }
  deferredToasts.push(options);
  while (deferredToasts.length > MAX_DEFERRED_TOASTS) deferredToasts.shift();
}

function flushDeferredToasts() {
  if (!deferredToasts.length || dialogOpen()) return;
  const items = deferredToasts.splice(0);
  for (const options of items) showToast(options);
}

function writeToastMessage(item, text) {
  let element = item.querySelector('.toast-message');
  if (!element) {
    element = document.createElement('span');
    element.className = 'toast-message';
    item.querySelector('.toast-content').append(element);
  }
  element.textContent = text;
}

/* Обновление текста уже показанного тоста (например, ошибка действия) нужно
   озвучить отдельно: live-роли у тоста нет. */
function setToastMessage(item, text) {
  writeToastMessage(item, text);
  const title = item.querySelector('.toast-title');
  announce([title ? title.textContent : '', text].filter(Boolean).join('. '));
}

/* Новый тост не вытесняет тот, в котором сейчас фокус. */
function trimToasts(host) {
  const active = document.activeElement;
  while (host.children.length > 4) {
    const victim = Array.from(host.children).find((child) => !(active && child.contains(active)));
    if (!victim) break;
    victim.remove();
  }
}

/* Успех скрывается сам через 6 с; пауза на hover и focus. Остальные ждут закрытия. */
const TOAST_TIMEOUT = 6000;

function showToast(options = {}) {
  const { type = 'info', action = null, id = '', persistent, userData = null } = options || {};
  let { title, message = '' } = options || {};
  if (Array.isArray(userData) && userData.length) {
    // The title is UI text; a folder named like the title must not mask it.
    title = translateText(title);
    message = translateWithData(message, userData);
  }
  /* Пока открыт диалог флоу, тост показываем внутри него: #toasts снаружи
     inert и иначе ждал бы закрытия. */
  const flowHost = dialogOpen() ? $('#toasts-flow') : null;
  const host = flowHost || $('#toasts');
  if (!host) return null;
  if (id) {
    const existing = host.querySelector(`[data-toast-id="${cssEscape(id)}"]`);
    if (existing) return existing;
  }
  if (!flowHost && dialogOpen()) { queueToast({ ...options }); return null; }
  const keep = persistent !== undefined ? persistent : type !== 'ok';
  const item = document.createElement('div');
  item.className = `toast toast--${type}`;
  if (id) item.dataset.toastId = id;
  item.innerHTML = `
    <span class="toast-icon" aria-hidden="true">${icon(TOAST_ICONS[type] || 'cloud')}</span>
    <div class="toast-content">
      <span class="toast-title"></span>
      ${message ? '<span class="toast-message"></span>' : ''}
      ${action ? `<div class="toast-actions"><button class="btn ${action.variant === 'danger' ? 'btn--danger' : 'btn--secondary'} btn--sm" type="button">${escapeHtml(action.label)}</button></div>` : ''}
    </div>
    <button class="toast-close" type="button" aria-label="Скрыть уведомление">${icon('close')}</button>`;
  const titleNode = item.querySelector('.toast-title');
  titleNode.textContent = title;
  if (Array.isArray(userData) && userData.length) titleNode.setAttribute('data-i18n-skip', '');
  if (message) {
    writeToastMessage(item, message);
    if (Array.isArray(userData) && userData.length) {
      const messageNode = item.querySelector('.toast-message');
      if (messageNode) messageNode.setAttribute('data-i18n-skip', '');
    }
  }

  const previousFocus = document.activeElement instanceof HTMLElement ? document.activeElement : null;
  let hideTimer = null;
  let deadline = 0;
  let remaining = 0;
  const close = (restoreFocus = false) => {
    if (hideTimer) { clearTimeout(hideTimer); hideTimer = null; }
    if (!item.isConnected) return;
    item.remove();
    if (restoreFocus && previousFocus && previousFocus !== document.body && previousFocus.isConnected) {
      previousFocus.focus({ preventScroll: true });
    }
  };
  const pause = () => {
    if (!hideTimer) return;
    clearTimeout(hideTimer);
    hideTimer = null;
    remaining = Math.max(0, deadline - Date.now());
  };
  const resume = () => {
    if (hideTimer || keep) return;
    if (remaining <= 0) { close(false); return; }
    deadline = Date.now() + remaining;
    hideTimer = setTimeout(() => close(false), remaining);
  };
  item.querySelector('.toast-close').addEventListener('click', () => close(true));

  const actionButton = item.querySelector('.toast-actions .btn');
  if (actionButton && action) {
    actionButton.addEventListener('click', async () => {
      if (isBusyControl(actionButton)) return;
      setBusy(actionButton, true);
      try {
        await action.onClick();
        close(false);
      } catch (error) {
        setBusy(actionButton, false);
        setToastMessage(item, friendlyError(error));
      }
    });
  }

  if (!keep) {
    remaining = TOAST_TIMEOUT;
    deadline = Date.now() + remaining;
    hideTimer = setTimeout(() => close(false), remaining);
    item.addEventListener('pointerenter', pause);
    item.addEventListener('pointerleave', resume);
    item.addEventListener('focusin', pause);
    item.addEventListener('focusout', (event) => {
      if (!item.contains(event.relatedTarget)) resume();
    });
  }
  host.append(item);
  trimToasts(host);
  announce([title, message].filter(Boolean).join('. '));
  return item;
}

function closeToast(id) {
  if (!id) return;
  const index = deferredToasts.findIndex((options) => options.id === id);
  if (index >= 0) deferredToasts.splice(index, 1);
  const item = $(`#toasts [data-toast-id="${cssEscape(id)}"]`);
  if (item) item.remove();
}

/* --- connection state ----------------------------------------------------- */

let retryBusy = false;

async function retryConnection(trigger) {
  if (retryBusy) return;
  retryBusy = true;
  if (trigger && trigger.isConnected) setBusy(trigger, true);
  try {
    await loadData();
    if ($('#app-view').hidden && $('#setup-view').hidden) route();
    else render();
    startPolling();
  } catch {
    setOffline(true);
  } finally {
    retryBusy = false;
    if (trigger && trigger.isConnected) setBusy(trigger, false);
  }
}

/* Офлайн — полоса под шапкой, а не отдельный экран: данные в ячейках
   остаются последними известными, фокус никуда не переводится. */
function setOffline(value) {
  const dot = $('#offline-dot');
  if (dot) dot.hidden = !value;
  for (const bar of $$('[data-offline-bar]')) bar.hidden = !value;
  document.body.classList.toggle('is-offline', !!value);
  if (value && !offlineShown) offlineShown = true;
  if (!value && offlineShown) {
    offlineShown = false;
    announce('Связь с сервером восстановлена');
  }
}

/* --- boot screen and first request ---------------------------------------- */

/* Опрос — один запрос в полёте и следующий тик только после его завершения.
   Иначе на медленной сети два тика идут параллельно и старый ответ
   перезаписывает новый. */
let pollTimer = null;
let pollInFlight = false;
let pollSeq = 0;
let pollFailures = 0;
const POLL_INTERVAL = 2500;
const POLL_MAX_BACKOFF = 30000;

function hideBoot() {
  const boot = $('#boot-view');
  if (boot) { boot.hidden = true; boot.removeAttribute('aria-busy'); }
}

function stopPolling() {
  if (pollTimer) {
    clearTimeout(pollTimer);
    pollTimer = null;
  }
}

function pollDelay() {
  if (!pollFailures) return POLL_INTERVAL;
  /* Экспоненциальный backoff, но не чаще раза в 30 с на плохой сети. */
  return Math.min(POLL_MAX_BACKOFF, POLL_INTERVAL * (2 ** Math.min(pollFailures, 4)));
}

function scheduleTick(delay = pollDelay()) {
  if (pollTimer) clearTimeout(pollTimer);
  pollTimer = setTimeout(() => { tick(); }, delay);
}

function startPolling() {
  stopPolling();
  pollFailures = 0;
  if (document.hidden || pollInFlight) return;
  /* Первый тик — по обычному интервалу: данные только что загружены стартом. */
  scheduleTick();
}

/* --- data ----------------------------------------------------------------- */

/* Каждый ответ получает номер: если за время запроса состояние уже обновил
   более новый запрос, устаревший ответ не перезаписывает его. */
let loadSeq = 0;

async function loadData() {
  const seq = ++loadSeq;
  const [snapshot, sys] = await Promise.all([
    api('/api/state', { timeout: API_TIMEOUT.read }),
    api('/api/system', { timeout: API_TIMEOUT.read }).catch(() => null),
  ]);
  if (seq !== loadSeq) return false;
  state = snapshot || { accounts: [], jobs: [], downloads: '/downloads' };
  for (const account of state.accounts || []) {
    const login = accountLogin(account);
    if (login) accountLogins.set(account.id, login);
  }
  if (sys) system = sys;
  syncJobNotifications();
  setOffline(false);
  return true;
}

async function tick() {
  pollTimer = null;
  if (document.hidden) return;
  if (pollInFlight) { scheduleTick(); return; }
  pollInFlight = true;
  const seq = ++pollSeq;
  try {
    const fresh = await loadData();
    if (seq !== pollSeq || !fresh) return;
    pollFailures = 0;
    if ($('#app-view').hidden && $('#setup-view').hidden) { route(); return; }
    render();
    if (folder.context === 'flow-review' && !flowBusy) { renderReview(); renderFlowFooter(); }
  } catch {
    if (seq !== pollSeq) return;
    pollFailures += 1;
    setOffline(true);
  } finally {
    pollInFlight = false;
    if (seq === pollSeq && !document.hidden) scheduleTick();
  }
}

/* На скрытой вкладке не опрашиваем сервер; при возврате — сразу и без backoff. */
document.addEventListener('visibilitychange', () => {
  if (document.hidden) { stopPolling(); return; }
  pollFailures = 0;
  if (pollInFlight) return;
  scheduleTick(0);
});

/* После успешной мутации перечитываем состояние. Сбой обновления не отменяет
   уже подтверждённый ответом API результат операции — это отдельное
   предупреждение, а статус операции не меняется. */
async function refreshAfterAction() {
  try {
    await loadData();
    render();
    return true;
  } catch (error) {
    showToast({
      type: 'warn', id: 'refresh-failed',
      title: 'Не удалось обновить данные',
      message: friendlyError(error),
      action: {
        label: 'Обновить',
        onClick: async () => { if (await refreshAfterAction()) closeToast('refresh-failed'); },
      },
    });
    return false;
  }
}

/* --- routing -------------------------------------------------------------- */

function route() {
  let hash = location.hash || '#/';
  if (hash !== '#/' && hash !== '#/setup') {
    history.replaceState(null, '', '#/');
    hash = '#/';
  }
  /* Смена hash закрывает модальные диалоги: иначе они висят поверх другого
     экрана и держат focus trap. DELETE аккаунта не прерываем. */
  closeDialogsForRoute();
  hideBoot();
  if (hash === '#/setup') { showSetup(); return; }
  /* Уходим из мастера: незавершённый вход через Яндекс отменяем на сервере,
     чтобы не держать слот и не продолжать опрос на скрытом экране. */
  stopYandexFlow({ cancel: true });
  yandexAuth.statusSeq += 1;
  clearWizardSecrets();
  showApp();
  render();
}

function showApp() {
  $('#setup-view').hidden = true;
  $('#app-view').hidden = false;
  hideBoot();
}

function showSetup() {
  $('#app-view').hidden = true;
  $('#setup-view').hidden = false;
  hideBoot();
  /* Повторный вход в мастер не должен наследовать чужой незавершённый поток. */
  stopYandexFlow({ cancel: true });
  resetYandexState();
  yandexAuth.available = yandexAvailable;
  yandexAuth.managed = false;
  wizard = {
    method: 'yandex',
    accountID: '',
    login: '',
    fields: {},
    methodTouched: false,
    knownAccounts: state.accounts.map(account => account.id),
  };
  homeMode = '';
  renderSetup();
  refreshYandexAvailability();
}

/* --- setup wizard --------------------------------------------------------- */

function renderSetup(options = {}) {
  const focusTitle = options.focusTitle !== false;
  if (!availableMethods().includes(wizard.method)) wizard.method = 'webdav';
  $('#setup-body').innerHTML = setupStepBody();
  $('#setup-error').textContent = '';
  stopValidateHint();
  setSetupFieldsDisabled(false);
  const actions = $('#setup-actions');
  const next = $('#setup-next');
  setBusy(next, false);
  if (actions) actions.hidden = false;
  next.hidden = false;
  next.textContent = wizard.method === 'yandex' && !yandexAuth.available
    ? 'Сохранить и получить QR'
    : 'Подключиться';
  if (wizard.method === 'yandex') {
    if (yandexAuth.available === true) {
      /* Уже настроенный QR: главное действие — «Войти через Яндекс» в теле. */
      next.hidden = true;
    } else if (yandexAuth.status === 'waiting') {
      next.hidden = true;
      if (actions) actions.hidden = true;
    }
  }
  /* Live-регион способа заполняем после вставки разметки: пустой узел,
     созданный вместе с панелью, не озвучивается, а изменение — да. */
  syncYandexLive();
  paintYandexQR();
  if (focusTitle) focusSetupTitle();
}

function focusSetupTitle() {
  const title = $('#setup-body .setup-title');
  if (!title) return;
  title.setAttribute('tabindex', '-1');
  title.focus({ preventScroll: true });
}

function setupError(message) { $('#setup-error').textContent = message || ''; }

function saveSetupFields() {
  const map = { 'f-user': 'user', 'f-pass': 'pass', 'f-client': 'clientID', 'f-secret': 'clientSecret' };
  for (const [id, key] of Object.entries(map)) {
    const element = document.getElementById(id);
    if (element) wizard.fields[key] = element.value;
  }
}

/* Пароль и секрет приложения не держим в памяти дольше, чем нужно. */
function clearWizardSecrets() {
  delete wizard.fields.pass;
  delete wizard.fields.clientSecret;
  const secret = document.getElementById('f-secret');
  if (secret) secret.value = '';
  const pass = document.getElementById('f-pass');
  if (pass) pass.value = '';
}

function resetWizardFields() {
  wizard.fields = {};
  const pass = document.getElementById('f-pass');
  if (pass) pass.value = '';
  const secret = document.getElementById('f-secret');
  if (secret) secret.value = '';
}

function chooseMethod(method) {
  if (!method || !availableMethods().includes(method)) return;
  saveSetupFields();
  wizard.methodTouched = true;
  if (method !== wizard.method) {
    /* Уход со способа «Яндекс» отменяет незавершённый поток на сервере. */
    if (wizard.method === 'yandex') {
      stopYandexFlow({ cancel: true });
      resetYandexState();
    }
    wizard.method = method;
    renderSetup({ focusTitle: false });
    announce(SETUP_METHODS[method]);
  }
  /* Фокус остаётся на выбранном сегменте: Tab ведёт дальше в форму. */
  const option = document.getElementById(`method-${wizard.method}`);
  if (option) option.focus({ preventScroll: true });
}

async function finishConnect(account) {
  wizard.accountID = account.id;
  const enteredLogin = wizard.method === 'webdav' ? String(wizard.fields.user || '').trim() : '';
  const login = accountLogin(account) || enteredLogin;
  wizard.login = login;
  if (login) accountLogins.set(account.id, login);
  try { await loadData(); } catch { /* the wizard stays usable */ }
  if (!state.accounts.some(item => item.id === account.id)) state.accounts.push(account);
  activateAccount(account.id);
  clearWizardSecrets();
  focusStartAfterRender = true;
  location.hash = '#/';
  lastCloudAttempt = 0;
  ensureCloudUsage(true);
}

/* --- проверка доступа до создания аккаунта -------------------------------- */

/* POST /api/accounts/validate подтверждает доступ, и только после этого
   создаётся аккаунт: при ошибке шаг 1 остаётся как был, а в сценарии «Войти
   заново» старый рабочий аккаунт не удаляется до успеха. */
const VALIDATE_HINT_DELAY = 2400;
const VALIDATE_HINT_TEXT = 'Проверяем доступ к Яндекс Диску…';
const VALIDATE_FIELD_TARGET = {
  user: '#f-user', login: '#f-user', url: '#f-user',
  password: '#f-pass', pass: '#f-pass',
};

function setupStatus(message) {
  const node = $('#setup-status');
  if (node) node.textContent = message || '';
}

/* Медленную проверку показываем один раз, чтобы интерфейс не мигал. */
function startValidateHint() {
  stopValidateHint();
  validateHintTimer = setTimeout(() => {
    validateHintTimer = null;
    if (setupBusy) setupStatus(VALIDATE_HINT_TEXT);
  }, VALIDATE_HINT_DELAY);
}

function stopValidateHint() {
  if (validateHintTimer) {
    clearTimeout(validateHintTimer);
    validateHintTimer = null;
  }
  setupStatus('');
}

/* Пока идёт проверка и создание, поля и переход назад недоступны. */
function setSetupFieldsDisabled(disabled) {
  const scope = $('#setup-body');
  if (scope) {
    for (const element of scope.querySelectorAll('input, textarea, button')) element.disabled = !!disabled;
  }
  const back = $('#setup-back');
  if (back) back.disabled = !!disabled;
}

/* Ответ проверки → понятная ошибка у поля. Технические детали (rclone,
   ответы провайдера, HTTP-коды) пользователю не показываем. */
function validationFailure(error) {
  const data = (error && error.data) || {};
  const status = Number(error && error.status) || 0;
  const code = String(data.code || '');
  if (code === 'invalid_request') {
    if (!data.field) {
      return { message: 'Не удалось проверить данные — обновите страницу и попробуйте ещё раз.' };
    }
    if (data.field === 'password' || data.field === 'pass') {
      return { field: 'password', message: 'Проверьте пароль приложения: сервер не принял данные.' };
    }
    return { field: 'user', message: 'Проверьте логин: сервер не принял данные.' };
  }
  if (code === 'auth_failed') {
    return { field: 'password', message: 'Неверный логин или пароль приложения. Если пароль создан только что, Яндекс активирует его через 2–3 часа.' };
  }
  if (code === 'webdav_unavailable') {
    return { message: 'WebDAV недоступен — нужен Яндекс 360.' };
  }
  if (status === 0 || status >= 500 || code === 'upstream_error' || code === 'timeout') {
    return { message: 'Сервер не ответил — попробуйте ещё раз.' };
  }
  return { message: 'Не удалось проверить доступ к Яндекс Диску. Попробуйте ещё раз.' };
}

async function validateAccount(body) {
  try {
    await api('/api/accounts/validate', { method: 'POST', timeout: API_TIMEOUT.external, body: JSON.stringify(body) });
    return { ok: true };
  } catch (error) {
    /* TODO: временный фолбэк для старого сервера без POST /api/accounts/validate.
       Пока ручки нет (404/405), создаём аккаунт как раньше — экран не ломаем.
       Когда образ с проверкой станет обязательным, эту ветку удалить. */
    if (error && (error.status === 404 || error.status === 405)) return { ok: true, legacy: true };
    return { ok: false, ...validationFailure(error) };
  }
}

/* Ошибка без поля — над футером, ошибка поля — под контролом. */
function showConnectError(failure) {
  const target = failure && failure.field ? $(VALIDATE_FIELD_TARGET[failure.field] || '') : null;
  if (target && failure.message) {
    setFieldError(target, failure.message);
    return;
  }
  setupError((failure && failure.message) || 'Не удалось проверить доступ к Яндекс Диску. Попробуйте ещё раз.');
}

async function connectCloud() {
  const scope = $('#setup-body');
  clearFieldErrors(scope);
  setupError('');
  const user = (wizard.fields.user || '').trim();
  const password = String(wizard.fields.pass || '').trim();
  if (!user) { setFieldError($('#f-user'), 'Укажите логин.'); return; }
  if (!password) { setFieldError($('#f-pass'), 'Укажите пароль приложения.'); return; }
  const body = { name: 'Яндекс Диск', provider: 'webdav', url: 'https://webdav.yandex.ru', user, password };
  const checked = await validateAccount(body);
  if (!checked.ok) { showConnectError(checked); return; }
  const account = await api('/api/accounts', { method: 'POST', timeout: API_TIMEOUT.external, body: JSON.stringify(body) });
  await finishConnect(account);
}

/* Один путь подключения: форма шага 1 (submit или кнопка) вызывает runConnect. */
async function runConnect() {
  const next = $('#setup-next');
  /* Кнопка не disabled, а aria-disabled: фокус не теряется, повторный
     Enter/клик отсекаем здесь. */
  if (setupBusy || isBusyControl(next)) return;
  setupError('');
  saveSetupFields();
  const scope = $('#setup-body');
  setBusy(next, true);
  setupBusy = true;
  setSetupFieldsDisabled(true);
  startValidateHint();
  try {
    await connectCloud();
  } catch (error) {
    const target = serverFieldTarget(scope, error);
    if (target) setFieldError(target, friendlyError(error));
    else setupError(friendlyError(error));
  } finally {
    stopValidateHint();
    setupBusy = false;
    setSetupFieldsDisabled(false);
    setBusy($('#setup-next'), false);
    /* Фокус — на поле с ошибкой: скринридер прочитает её из aria-describedby.
       Если ошибка общая, возвращаем фокус на «Подключиться», а не на body. */
    const invalid = scope ? scope.querySelector('.control.has-error input, .control.has-error textarea') : null;
    if (invalid) invalid.focus({ preventScroll: true });
    else if (document.activeElement === document.body) $('#setup-next').focus({ preventScroll: true });
  }
}

async function onSetupNext() {
  const next = $('#setup-next');
  if (setupBusy || isBusyControl(next)) return;
  /* У Яндекс-входа своя кнопка «Получить код» в панели: футер не участвует. */
  if (wizard.method === 'yandex') {
    if (!yandexAuth.available) saveYandexSetup();
    else startYandexDevice();
    return;
  }
  setupError('');
  wizard.methodTouched = true;
  saveSetupFields();
  /* Настоящая форма: так менеджер паролей видит отправку и предлагает
     сохранить вход. Для токена форма тоже настоящая, просто без пароля. */
  const form = document.getElementById('setup-form');
  if (form && typeof form.requestSubmit === 'function') { form.requestSubmit(); return; }
  await runConnect();
}

function onSetupBack() {
  if (setupBusy) return;
  setupError('');
  resetWizardFields();
  stopYandexFlow({ cancel: true });
  location.hash = '#/';
}

/* --- вход через Яндекс: получение кода и опрос ---------------------------- */

function clearYandexTimers() {
  if (yandexAuth.tickTimer) {
    clearInterval(yandexAuth.tickTimer);
    yandexAuth.tickTimer = null;
  }
  if (yandexAuth.pollTimer) {
    clearTimeout(yandexAuth.pollTimer);
    yandexAuth.pollTimer = null;
  }
}

/* Сброс состояния способа без обращения к серверу. Доступность способа
   (yandexAuth.available) при этом сохраняется: её решает статус сервера. */
function resetYandexState() {
  clearYandexTimers();
  yandexAuth.status = 'idle';
  yandexAuth.flowId = '';
  yandexAuth.userCode = '';
  yandexAuth.verificationUrl = YANDEX_DEVICE_URL;
  yandexAuth.expiresAt = 0;
  yandexAuth.remaining = 0;
  yandexAuth.message = '';
  yandexAuth.retryLabel = 'Получить код';
  yandexAuth.hasCode = false;
  yandexAuth.pollInFlight = false;
  yandexAuth.pollSeq += 1;
}

/* Отмена потока: останавливаем таймеры и, если поток был активен, удаляем
   его на сервере. При закрытии вкладки запрос уходит keepalive — ответа
   страница уже не ждёт. */
function stopYandexFlow({ cancel = false, keepalive = false } = {}) {
  const flowId = yandexAuth.flowId;
  const active = yandexAuth.status === 'waiting' || yandexAuth.status === 'starting';
  const finished = yandexAuth.status === 'done';
  clearYandexTimers();
  yandexAuth.pollSeq += 1;
  yandexAuth.pollInFlight = false;
  yandexAuth.flowId = '';
  if (!finished) yandexAuth.status = 'idle';
  if (cancel && active && flowId) deleteYandexFlow(flowId, keepalive);
}

function deleteYandexFlow(flowId, keepalive = false) {
  if (!flowId) return;
  const path = `/api/oauth/yandex/device/${encodeURIComponent(flowId)}`;
  try {
    if (keepalive) {
      fetch(path, { method: 'DELETE', keepalive: true }).catch(() => {});
      return;
    }
    api(path, { method: 'DELETE', timeout: 8000 }).catch(() => {});
  } catch {
    /* Отмена — вспомогательный запрос: сбой сети не должен ничего ломать. */
  }
}

/* Проверка на старте мастера: настроен ли QR-вход. */
async function refreshYandexAvailability() {
  const seq = ++yandexAuth.statusSeq;
  let available = false;
  let managed = false;
  try {
    const data = await api('/api/oauth/yandex/status', { timeout: API_TIMEOUT.read });
    available = !!(data && data.available === true);
    managed = !!(data && data.managed === true);
  } catch {
    /* Старый сервер или нет связи: способ просто не показываем. */
    available = false;
  }
  if (seq !== yandexAuth.statusSeq) return;
  yandexAvailable = available;
  yandexAuth.available = available;
  yandexAuth.managed = managed;
  if ($('#setup-view').hidden || wizard.method !== 'yandex') return;
  saveSetupFields();
  const focus = captureSetupFocus();
  renderSetup({ focusTitle: false });
  restoreSetupFocus(focus);
  if (available && yandexAuth.status === 'idle') startYandexDevice();
}

function hasWizardInput() {
  const fields = wizard.fields || {};
  return Boolean(String(fields.user || '').trim() || fields.pass || fields.clientID || fields.clientSecret);
}

function captureSetupFocus() {
  const active = document.activeElement;
  if (!active || !active.id || !active.closest || !active.closest('#setup-body')) return null;
  return { id: active.id, start: active.selectionStart, end: active.selectionEnd };
}

function restoreSetupFocus(snapshot) {
  if (!snapshot || !snapshot.id) return;
  const element = document.getElementById(snapshot.id);
  if (!element) return;
  element.focus({ preventScroll: true });
  if (typeof snapshot.start === 'number') {
    try { element.setSelectionRange(snapshot.start, snapshot.end); } catch { /* не поле ввода */ }
  }
}

function yandexStartFailureMessage(error) {
  const status = Number(error && error.status) || 0;
  if (status === 429) return 'Слишком много попыток, подождите минуту.';
  if (status === 400) return 'Проверьте настройки QR-входа и попробуйте ещё раз.';
  if (status === 502) return 'Яндекс не выдал код. Подождите минуту и попробуйте ещё раз.';
  return friendlyError(error) || 'Не удалось получить код. Попробуйте ещё раз.';
}

async function resetYandexSetup() {
  if (yandexAuth.managed) return;
  setupStatus('Удаляем настройки…');
  try {
    await api('/api/oauth/yandex/setup', { method: 'DELETE', timeout: API_TIMEOUT.mutate });
    yandexAuth.available = false;
    yandexAuth.managed = false;
    yandexAuth.status = 'idle';
    setupStatus('');
    renderSetup({ focusTitle: false });
  } catch (error) {
    setupStatus('');
    setupError(friendlyError(error) || 'Не удалось изменить настройки QR-входа.');
  }
}

async function saveYandexSetup() {
  const clientID = String(wizard.fields.clientID || '').trim();
  const clientSecret = String(wizard.fields.clientSecret || '').trim();
  if (!clientID) { setFieldError($('#f-client'), 'Вставьте ID приложения.'); return; }
  if (!clientSecret) { setFieldError($('#f-secret'), 'Вставьте секрет приложения.'); return; }
  const button = $('#setup-next');
  if (button) setBusy(button, true);
  setupStatus('Сохраняем настройки…');
  try {
    await api('/api/oauth/yandex/setup', {
      method: 'POST',
      timeout: API_TIMEOUT.external,
      body: JSON.stringify({ clientId: clientID, clientSecret }),
    });
    yandexAuth.available = true;
    yandexAuth.managed = false;
    yandexAuth.status = 'idle';
    delete wizard.fields.clientSecret;
    setupStatus('');
    renderSetup({ focusTitle: false });
    startYandexDevice();
  } catch (error) {
    setupStatus('');
    const field = error && error.data && error.data.field;
    if (field === 'clientId') setFieldError($('#f-client'), friendlyError(error));
    else if (field === 'clientSecret') setFieldError($('#f-secret'), friendlyError(error));
    else setupError(friendlyError(error) || 'Не удалось сохранить настройки QR-входа.');
  } finally {
    if (button && button.isConnected) setBusy(button, false);
  }
}

async function startYandexDevice() {
  if (setupBusy || yandexAuth.status === 'starting' || yandexAuth.status === 'waiting') return;
  saveSetupFields();
  const attempt = ++yandexAuth.pollSeq;
  const trigger = document.getElementById('yandex-start') || document.getElementById('yandex-retry');
  yandexAuth.status = 'starting';
  yandexAuth.message = '';
  setupError('');
  setupStatus('Получаем код…');
  if (trigger) setBusy(trigger, true);
  let data = null;
  let failure = null;
  try {
    data = await api('/api/oauth/yandex/device/start', {
      method: 'POST',
      timeout: API_TIMEOUT.external,
      body: JSON.stringify({ name: YANDEX_ACCOUNT_NAME }),
    });
  } catch (error) {
    failure = error;
  }
  setupStatus('');
  if (trigger && trigger.isConnected) setBusy(trigger, false);
  /* Пока шёл запрос, мастер могли закрыть или сменить способ. */
  if (attempt !== yandexAuth.pollSeq || $('#setup-view').hidden || wizard.method !== 'yandex' || yandexAuth.status !== 'starting') {
    if (data && data.flowId) deleteYandexFlow(String(data.flowId));
    return;
  }
  const retryLabel = yandexAuth.hasCode ? 'Получить новый код' : 'Получить код';
  if (failure) {
    failYandex(yandexStartFailureMessage(failure), { retryLabel });
    return;
  }
  if (!data || !data.flowId || !data.userCode) {
    failYandex('Сервер вернул неполные данные. Попробуйте ещё раз.', { retryLabel });
    return;
  }
  const lifetime = Number(data.expiresIn) > 0 ? Math.min(600, Math.max(1, Math.floor(Number(data.expiresIn)))) : 600;
  yandexAuth.status = 'waiting';
  yandexAuth.flowId = String(data.flowId);
  yandexAuth.userCode = String(data.userCode);
  yandexAuth.verificationUrl = safeHttpUrl(data.verificationUrl, YANDEX_DEVICE_URL);
  yandexAuth.expiresAt = Date.now() + lifetime * 1000;
  yandexAuth.remaining = lifetime;
  yandexAuth.pollDelay = Math.max(YANDEX_POLL_MS, (Number(data.interval) || 0) * 1000);
  yandexAuth.hasCode = true;
  yandexAuth.retryLabel = 'Получить новый код';
  renderSetup({ focusTitle: false });
  startYandexTimers();
  /* Фокус — на код: он главный элемент экрана и читается целиком. */
  const code = document.getElementById('yandex-code');
  if (code) code.focus({ preventScroll: true });
}

function startYandexTimers() {
  clearYandexTimers();
  updateYandexTimer();
  yandexAuth.tickTimer = setInterval(updateYandexTimer, 1000);
  scheduleYandexPoll(yandexAuth.pollDelay || YANDEX_POLL_MS);
}

function updateYandexTimer() {
  if (yandexAuth.status !== 'waiting') return;
  const remaining = Math.max(0, Math.ceil((yandexAuth.expiresAt - Date.now()) / 1000));
  yandexAuth.remaining = remaining;
  const value = document.getElementById('yandex-timer-value');
  if (value) value.textContent = formatCountdown(remaining);
  if (remaining <= 0) expireYandexCode();
}

function scheduleYandexPoll(delay = YANDEX_POLL_MS) {
  if (yandexAuth.pollTimer) clearTimeout(yandexAuth.pollTimer);
  yandexAuth.pollTimer = setTimeout(pollYandexDevice, delay);
}

async function pollYandexDevice() {
  yandexAuth.pollTimer = null;
  if (yandexAuth.status !== 'waiting' || !yandexAuth.flowId || yandexAuth.pollInFlight) return;
  const flowId = yandexAuth.flowId;
  const seq = ++yandexAuth.pollSeq;
  yandexAuth.pollInFlight = true;
  let data = null;
  let error = null;
  try {
    data = await api(`/api/oauth/yandex/device/${encodeURIComponent(flowId)}`, { timeout: API_TIMEOUT.read });
  } catch (caught) {
    error = caught;
  } finally {
    yandexAuth.pollInFlight = false;
  }
  /* Ответ устарел: поток отменили, истёк или уже завершился. */
  if (seq !== yandexAuth.pollSeq || yandexAuth.status !== 'waiting' || yandexAuth.flowId !== flowId) return;
  if (error) {
    const status = Number(error.status) || 0;
    if (status === 404) {
      failYandex('Код истёк', { expired: true, hasCode: true, retryLabel: 'Получить новый код' });
      return;
    }
    if (status === 429) {
      failYandex('Слишком много попыток, подождите минуту.', { hasCode: true, retryLabel: 'Получить новый код' });
      return;
    }
    if (status === 0 || status >= 500) {
      /* Сеть моргнула: поток на сервере жив, просто продолжаем ждать. */
      setYandexLive('Нет связи. Повторяем…');
      scheduleYandexPoll(yandexAuth.pollDelay || YANDEX_POLL_MS);
      return;
    }
    failYandex(friendlyError(error), { hasCode: true, retryLabel: 'Получить новый код' });
    return;
  }
  const status = String((data && data.status) || '');
  if (status === 'done') {
    await completeYandexFlow(data && data.account);
    return;
  }
  if (status === 'error') {
    const message = clearServerText(data && data.message) || 'Яндекс не подтвердил вход. Попробуйте ещё раз.';
    failYandex(message, { hasCode: true, retryLabel: 'Получить новый код' });
    return;
  }
  setYandexLive('Ждём подтверждение…');
  scheduleYandexPoll(yandexAuth.pollDelay || YANDEX_POLL_MS);
}

function expireYandexCode() {
  if (yandexAuth.status !== 'waiting') return;
  const flowId = yandexAuth.flowId;
  if (flowId) deleteYandexFlow(flowId);
  failYandex('Код истёк', { expired: true, hasCode: true, retryLabel: 'Получить новый код' });
}

/* Ошибка или истечение: останавливаем таймеры, показываем сообщение и
   возвращаем фокус на кнопку повторного получения кода. */
function failYandex(message, options = {}) {
  clearYandexTimers();
  yandexAuth.pollSeq += 1;
  yandexAuth.pollInFlight = false;
  yandexAuth.flowId = '';
  yandexAuth.status = options.expired ? 'expired' : 'error';
  yandexAuth.message = message || '';
  if (options.hasCode !== undefined) yandexAuth.hasCode = options.hasCode;
  yandexAuth.retryLabel = options.retryLabel || (yandexAuth.hasCode ? 'Получить новый код' : 'Получить код');
  if ($('#setup-view').hidden || wizard.method !== 'yandex') return;
  renderSetup({ focusTitle: false });
  focusYandexRetry();
}

/* Подтверждение получено: аккаунт уже создан на сервере, поэтому второй
   POST /api/accounts не отправляем — переходим к выбору папки. */
async function completeYandexFlow(account) {
  if (yandexAuth.status !== 'waiting') return;
  yandexAuth.status = 'done';
  yandexAuth.flowId = '';
  yandexAuth.pollSeq += 1;
  clearYandexTimers();
  setYandexLive('Вход подтверждён.');
  let target = account && account.id ? account : null;
  if (!target) {
    /* Ответ без аккаунта: подключение уже создано, просто перечитываем. */
    try { await loadData(); } catch { /* покажем сообщение ниже */ }
    target = state.accounts.find(item => !wizard.knownAccounts.includes(item.id));
  }
  if (!target || !target.id) {
    showToast({
      type: 'warn', id: 'yandex-account',
      title: 'Вход подтверждён',
      message: 'Не удалось прочитать подключение. Вернитесь на главный экран и откройте мастер снова.',
    });
    location.hash = '#/';
    return;
  }
  try {
    await finishConnect(target);
  } catch {
    showToast({
      type: 'warn', id: 'yandex-followup',
      title: 'Вход подтверждён',
      message: 'Экран не обновился. Вернитесь на главный экран и обновите страницу.',
    });
    location.hash = '#/';
  }
}

function cancelYandexAttempt() {
  if (yandexAuth.status !== 'waiting') return;
  stopYandexFlow({ cancel: true });
  resetYandexState();
  renderSetup({ focusTitle: false });
  const start = document.getElementById('yandex-start');
  if (start) start.focus({ preventScroll: true });
  announce('Вход через Яндекс отменён');
}

/* Показ/скрытие пароля: type переключается на месте, autocomplete сохраняется. */
function togglePassword() {
  const input = document.getElementById('f-pass');
  const button = document.getElementById('f-pass-toggle');
  if (!input || !button) return;
  const reveal = input.type === 'password';
  input.type = reveal ? 'text' : 'password';
  button.setAttribute('aria-pressed', reveal ? 'true' : 'false');
  button.setAttribute('aria-label', reveal ? 'Скрыть пароль' : 'Показать пароль');
  button.title = reveal ? 'Скрыть пароль' : 'Показать пароль';
  button.innerHTML = icon(reveal ? 'eyeOff' : 'eye');
  input.focus({ preventScroll: true });
}

/* --- тема ----------------------------------------------------------------- */

/* Тема выбрана в <head> до style.css; здесь только переключение и состояние
   кнопки. Производные данные (meta theme-color, aria-pressed) держим
   синхронными с data-theme, чтобы скринридер и адресная строка не врали. */
const THEME_KEY = 'cloudferry-theme';
const THEME_COLORS = { light: '#f5f4f8', dark: '#16151a' };

function currentTheme() {
  return document.documentElement.getAttribute('data-theme') === 'dark' ? 'dark' : 'light';
}

function syncThemeControls() {
  const theme = currentTheme();
  for (const button of $$('.js-theme-set')) {
    button.setAttribute('aria-pressed', button.dataset.themeValue === theme ? 'true' : 'false');
  }
}

function applyTheme(theme, persist) {
  const next = theme === 'dark' ? 'dark' : 'light';
  document.documentElement.setAttribute('data-theme', next);
  document.documentElement.style.colorScheme = next;
  const meta = document.querySelector('meta[name="theme-color"]');
  if (meta) meta.setAttribute('content', THEME_COLORS[next]);
  if (persist) {
    try { localStorage.setItem(THEME_KEY, next); } catch { /* приватный режим */ }
  }
  syncThemeControls();
}

for (const button of $$('.js-theme-set')) {
  button.addEventListener('click', () => {
    applyTheme(button.dataset.themeValue, true);
    announce(button.dataset.themeValue === 'dark' ? 'Тёмная тема' : 'Светлая тема');
  });
}
syncThemeControls();

/* --- header: account panel ------------------------------------------------ */

function renderHeader() {
  const account = currentAccount();
  const switcher = $('#account-switcher');
  const settings = $('#settings-button');
  const dialog = $('#account-dialog');
  if (!account) {
    if (switcher) switcher.hidden = true;
    if (settings) settings.hidden = true;
    if (dialog && dialog.open) {
      accountFocusRestore = false;
      dialog.close();
    }
    return;
  }
  if (switcher) {
    switcher.hidden = false;
    renderAccountSwitcher(switcher, account);
  }
  if (settings) {
    settings.hidden = false;
    settings.dataset.status = accountAccess(account).tone;
  }
}

function accountInitials(account) {
  const label = accountLogin(account) || accountLabel(account) || 'А';
  return label.replace(/^@/, '').slice(0, 1).toUpperCase();
}

function accountSwitchSignature(accounts, activeID) {
  return JSON.stringify(accounts.map((account) => [
    account.id, accountLabel(account), accountInitials(account),
  ]).concat([['active', activeID]]));
}

function renderAccountSwitcher(switcher, activeAccount) {
  const accounts = state.accounts || [];
  const signature = accountSwitchSignature(accounts, activeAccount.id);
  if (switcher._signature !== signature) {
    switcher.innerHTML = accounts.map((account) => {
      const active = account.id === activeAccount.id;
      const name = accountLabel(account);
      const label = accountLogin(account) || name;
      return `<div class="account-pill${active ? ' is-active' : ''}" data-account-id="${escapeHtml(account.id)}">
        <button class="account-select" type="button" data-account-action="switch" data-id="${escapeHtml(account.id)}" aria-pressed="${active ? 'true' : 'false'}"><span class="account-avatar" aria-hidden="true" data-i18n-skip>${escapeHtml(accountInitials(account))}</span><span class="account-name" data-i18n-skip>${escapeHtml(label)}</span></button>
        <details class="account-menu"><summary aria-label="Меню аккаунта" title="Меню аккаунта">⋮</summary><div class="account-pop"><button type="button" data-account-action="switch" data-id="${escapeHtml(account.id)}">Переключить</button><button type="button" data-account-action="exit" data-id="${escapeHtml(account.id)}">Отключить</button><button type="button" data-account-action="add">Подключить ещё</button></div></details>
      </div>`;
    }).join('');
    switcher._signature = signature;
  }
  for (const pill of switcher.querySelectorAll('.account-pill')) {
    const active = pill.dataset.accountId === activeAccount.id;
    pill.classList.toggle('is-active', active);
    const select = pill.querySelector('.account-select');
    if (select) select.setAttribute('aria-pressed', active ? 'true' : 'false');
  }
}

/* Панель аккаунта — модальный диалог: браузер сам держит фокус внутри,
   Esc закрывает, а close-событие возвращает фокус на чип. */
function openAccountPanel() {
  const account = currentAccount();
  const dialog = $('#account-dialog');
  const chip = $('#settings-button');
  if (!account || !dialog || dialog.open) return;
  accountFocusRestore = true;
  setAccountProbeResult('', '');
  renderAccountPanel();
  dialog.showModal();
  if (chip) chip.setAttribute('aria-expanded', 'true');
  const title = $('#account-title');
  if (title) title.focus({ preventScroll: true });
  /* Место могло устареть: панель сама обновит цифры, когда ответит система. */
  ensureCloudUsage();
}

function closeAccountPanel(restoreFocus = true) {
  const dialog = $('#account-dialog');
  if (!dialog || !dialog.open) return false;
  accountFocusRestore = restoreFocus;
  dialog.close();
  return true;
}

function finishAccountDialog() {
  const chip = $('#settings-button');
  const dialog = $('#account-dialog');
  if (chip) chip.setAttribute('aria-expanded', 'false');
  resumeAfterDialog();
  const restore = accountFocusRestore;
  accountFocusRestore = true;
  if (!restore || !chip || !chip.isConnected || chip.hidden) return;
  if ($('#app-view').hidden) return;
  /* Поверх панели уже открыт диалог выхода — фокус вернёт его закрытие. */
  if (dialog && dialog.open) return;
  if ($$('dialog[open]').length) return;
  focusSoon(chip);
}

function usageText(about) {
  if (!about) return '';
  const total = Number(about.total) || 0;
  const used = Number(about.used) || 0;
  if (total > 0) return `Занято ${humanBytes(used)} из ${humanBytes(total)}`;
  if (used > 0) return `Занято ${humanBytes(used)}`;
  return '';
}

/* Проверка доступа: результат остаётся строкой внутри панели, без тоста.
   busy-состояние кнопки сохраняет фокус на месте. */
async function probeAccount(button) {
  const account = currentAccount();
  if (!account || probeBusy) return;
  probeBusy = true;
  lastCloudAttempt = Date.now();
  setBusy(button, true);
  setAccountProbeResult('busy', 'Проверяем доступ к Диску…');
  const dialog = $('#account-dialog');
  if (dialog) dialog.setAttribute('aria-busy', 'true');
  let data = null;
  let failure = null;
  try {
    data = await api(`/api/accounts/${encodeURIComponent(account.id)}/probe`, {
      method: 'POST', timeout: API_TIMEOUT.external,
    });
  } catch (error) {
    failure = error;
  }
  if (!failure) {
    if (data.knownUser && data.login) {
      const probed = String(data.login).trim();
      if (probed) accountLogins.set(account.id, probed);
    }
    const about = data.about || {};
    if (Number(about.total) > 0 || Number(about.used) > 0) {
      cloudUsage = {
        used: Number(about.used) || 0,
        total: Number(about.total) || 0,
        checkedAt: Date.now(),
        updatedAt: Date.now(),
        stale: false,
        accountId: account.id,
        fromSystem: false,
      };
    }
    lastCloudAttempt = Date.now();
  }
  /* Статус и время проверки приходят из account.checkedAt/status: перечитываем
     состояние, но сбой обновления не отменяет уже полученный ответ probe. */
  try { await loadData(); } catch { /* показываем последнее известное */ }
  renderAccountPanel();
  if (failure) {
    const fresh = currentAccount();
    const authExpired = !!fresh && fresh.id === account.id && fresh.status === 'needs-auth';
    setAccountProbeResult('error', authExpired
      ? 'Нужно войти заново: Яндекс Диск не принял сохранённый доступ.'
      : `Не удалось проверить доступ. ${friendlyError(failure)}`);
  } else {
    const note = usageText(data.about);
    setAccountProbeResult('ok', data.warning
      ? `Доступ есть. ${data.warning}`
      : `Доступ есть. ${note || 'Занятое место обновлено.'}`);
  }
  probeBusy = false;
  if (dialog) dialog.removeAttribute('aria-busy');
  if (button && button.isConnected) setBusy(button, false);
}

function openExitDialog() {
  closeAccountPanel(false);
  const dialog = $('#exit-dialog');
  if (!dialog || dialog.open) return;
  const error = $('#exit-error');
  if (error) { error.hidden = true; error.textContent = ''; }
  dialog.dataset.accountId = currentAccount()?.id || '';
  $('#exit-title').textContent = 'Выйти из аккаунта ' + accountLabel(currentAccount()) + '?';
  $('#exit-text').hidden = !activeJobs().length;
  dialog.showModal();
  const title = $('#exit-title');
  if (title) title.focus({ preventScroll: true });
}

async function confirmExit() {
  if (exitBusy) return;
  const dialog = $('#exit-dialog');
  const error = $('#exit-error');
  if (error) { error.hidden = true; error.textContent = ''; }
  const account = currentAccount();
  if (!account || account.id !== dialog.dataset.accountId) { if (dialog && dialog.open) dialog.close(); return; }
  exitBusy = true;
  /* Пока идёт DELETE, диалог не закрывается ни Esc, ни «Остаться»: операция
     уже отправлена и отменять её нельзя. */
  if (dialog) {
    dialog.setAttribute('aria-busy', 'true');
    setDialogCancelBlocked(dialog, true);
  }
  const button = $('#exit-confirm');
  setBusy(button, true);
  try {
    let failed = null;
    try {
      for (const job of activeJobs()) {
        suppressStatus(job.id, ['interrupted', 'canceled']);
        try { await api(`/api/jobs/${encodeURIComponent(job.id)}/stop`, { method: 'POST', timeout: API_TIMEOUT.mutate }); }
        catch (error) { if (error.status !== 409) throw error; }
      }
      /* Stop теперь асинхронный: DELETE блокируется, пока задача stopping или
         verifying. Ждём, пока записи аккаунта перестанут быть активными, и
         только тогда удаляем подключение. */
      const pending = await waitForAccountJobsToSettle(account.id);
      if (pending.length) {
        const checking = pending.some((job) => job.status === 'verifying');
        if (error && dialog && dialog.open) {
          error.hidden = false;
          error.textContent = checking
            ? 'Проверка файлов ещё идёт. Дождитесь её окончания и выйдите из аккаунта.'
            : 'Скачивание ещё останавливается. Подождите немного и повторите выход.';
        }
        return;
      }
      await api(`/api/accounts/${encodeURIComponent(account.id)}`, { method: 'DELETE', timeout: API_TIMEOUT.mutate });
    } catch (error) {
      failed = error;
    }
    if (failed) {
      /* Ошибка открытого диалога — внутри диалога, не тостом под top layer. */
      if (error && dialog && dialog.open) {
        error.hidden = false;
        error.textContent = friendlyError(failed);
      } else {
        showToast({ type: 'error', title: 'Не удалось выйти из Яндекс Диска', message: friendlyError(failed) });
      }
      return;
    }
    /* DELETE подтверждён сервером: локальное состояние обновляем сразу, чтобы
       интерфейс не показывал чужой аккаунт, даже если полное обновление
       данных затем не удастся. */
    cloudUsage = null;
    lastCloudAttempt = 0;
    state.accounts = (state.accounts || []).filter((item) => item.id !== account.id);
    state.jobs = (state.jobs || []).filter((job) => job.accountId !== account.id);
    activateAccount(currentAccount()?.id || '');
    if (dialog && dialog.open) dialog.close();
    render();
    showToast({ type: 'ok', title: 'Диск отключён' });
    const plus = $('.plus-tile');
    if (plus) plus.focus({ preventScroll: true });
    await refreshAfterAction();
  } finally {
    exitBusy = false;
    if (button && button.isConnected) setBusy(button, false);
    if (dialog) {
      dialog.removeAttribute('aria-busy');
      setDialogCancelBlocked(dialog, false);
    }
  }
}

/* Опрос состояния без перерисовки: выход из аккаунта должен дождаться, пока
   сервер подтвердит остановку всех задач, иначе DELETE ответит 409. */
async function waitForAccountJobsToSettle(accountId, timeoutMs = 15000) {
  const deadline = Date.now() + timeoutMs;
  for (;;) {
    const snapshot = await api('/api/state', { timeout: API_TIMEOUT.read });
    const jobs = snapshot && Array.isArray(snapshot.jobs) ? snapshot.jobs : [];
    const pending = jobs.filter((job) => {
      const owner = job.accountId || (state.accounts.length === 1 ? state.accounts[0].id : '');
      return owner === accountId && ACTIVE_STATUSES.includes(job.status);
    });
    if (!pending.length || Date.now() >= deadline) return pending;
    await new Promise((resolve) => setTimeout(resolve, 700));
  }
}

/* --- storage informer ----------------------------------------------------- */

function serverRoot() {
  const roots = Array.isArray(system.roots) ? system.roots : [];
  const dest = (flowDest || state.downloads || '/downloads').trim();
  const match = roots.find((root) => {
    if (!root || !root.path) return false;
    const base = String(root.path).replace(/\/+$/, '');
    return dest === base || dest.startsWith(`${base}/`);
  });
  return match || roots[0] || null;
}

/* Сводка /api/system относится к конкретному аккаунту: данные другого
   подключения или помеченные stale не выдаём за актуальные. */
function systemCloudMatchesAccount(account, cloud = system && system.cloud) {
  if (!cloud) return false;
  if (!account) return false;
  if (!cloud.accountId) return state.accounts.length === 1;
  return cloud.accountId === account.id;
}

/* Cloud usage comes from GET /api/system (background cache, no per-render
   network); the probe is only a fallback for when that cache has no numbers. */
function systemCloudUsage() {
  const cloud = system && system.cloud;
  const account = currentAccount();
  if (!cloud || cloud.status !== 'ok' || !systemCloudMatchesAccount(account, cloud)) return null;
  const total = cloud.total == null ? null : Number(cloud.total);
  const used = cloud.used == null ? null : Number(cloud.used);
  if (total == null && used == null) return null;
  return {
    used: Number.isFinite(used) ? used : 0,
    total: Number.isFinite(total) ? total : 0,
    stale: !!cloud.stale,
    updatedAt: cloud.updatedAt || '',
  };
}

/* cloudUsage живёт для одного аккаунта: при смене подключения и при
   needs-auth сбрасываем, чтобы не показать чужие цифры. */
function syncCloudUsageAccount() {
  const account = currentAccount();
  if (!cloudUsage) return;
  if (!account || cloudUsage.accountId !== account.id) cloudUsage = null;
}

function ensureCloudUsage(force = false) {
  const account = currentAccount();
  if (!account) return;
  const systemCloud = system && system.cloud;
  const systemMatches = systemCloudMatchesAccount(account, systemCloud);
  if (!force) {
    const cached = systemCloudUsage();
    if (cached && (cached.total > 0 || cached.used > 0)) {
      /* Устаревший снимок показываем как последнее известное значение,
         но не считаем его свежим и не блокируем проверку. */
      cloudUsage = {
        used: cached.used, total: cached.total,
        checkedAt: cached.stale ? 0 : Date.now(),
        updatedAt: cached.updatedAt || (cached.stale ? 0 : Date.now()),
        stale: cached.stale,
        accountId: account.id,
        fromSystem: true,
      };
      if (!cached.stale) return;
      if (Date.now() - lastCloudAttempt < 60000) return;
    }
    if (systemMatches && systemCloud && systemCloud.status === 'needs-auth') return;
  }
  if (cloudBusy) return;
  if (account.status === 'needs-auth') return;
  if (!force && Date.now() - lastCloudAttempt < 60000) return;
  if (!force && cloudUsage && cloudUsage.checkedAt && Date.now() - cloudUsage.checkedAt < 60000) return;
  cloudBusy = true;
  lastCloudAttempt = Date.now();
  api(`/api/accounts/${encodeURIComponent(account.id)}/probe`, { method: 'POST', timeout: API_TIMEOUT.external })
    .then((data) => {
      const about = data && data.about;
      if (about && currentAccount() && currentAccount().id === account.id) {
        cloudUsage = {
          used: Number(about.used) || 0,
          total: Number(about.total) || 0,
          checkedAt: Date.now(),
          updatedAt: Date.now(),
          stale: false,
          accountId: account.id,
          fromSystem: false,
        };
      }
    })
    .catch(() => { /* «—» in the informer, no toast for the silent check */ })
    .finally(() => {
      cloudBusy = false;
      renderAccount();
    });
}

/* Пара «138 из 214 ГБ» для аккаунта: число и единица в одной строке. */
function usageValuePair(used, total) {
  const units = ['Б', 'КБ', 'МБ', 'ГБ', 'ТБ'];
  let unit = 0;
  let base = Math.max(Number(total) || 0, Number(used) || 0);
  while (base >= 1024 && unit < 3) { base /= 1024; unit += 1; }
  const format = (value) => {
    const number = (Number(value) || 0) / (1024 ** unit);
    return number.toFixed(unit === 0 ? 0 : 1).replace('.', ',').replace(/,0$/, '');
  };
  const totalValue = Math.max(0, Number(total) || 0);
  return {
    used: format(used),
    rest: totalValue > 0 ? `из ${format(totalValue)}\u00A0${units[unit]}` : units[unit],
  };
}

/* «138 из 214 ГБ» без слова «Занято»: подпись уже стоит рядом. */
function cloudUsageShort(usage) {
  if (!usage) return '';
  const used = Math.max(0, Number(usage.used) || 0);
  const total = Math.max(0, Number(usage.total) || 0);
  if (!(used > 0 || total > 0)) return '';
  const pair = usageValuePair(used, total);
  return `${pair.used}\u00A0${pair.rest}`;
}

/* Свежесть данных Диска: server tick или probe обновляет updatedAt.
   Пять минут — граница, после которой число помечается как последнее
   известное, даже если сервер не успел поставить stale. */
const CLOUD_STALE_MS = 5 * 60 * 1000;

const cloudStamp = (value) => {
  if (!value) return 0;
  const ms = typeof value === 'number' ? value : Date.parse(String(value));
  return Number.isFinite(ms) && ms > 0 ? ms : 0;
};

function cloudUsageStamp(usage) {
  if (!usage) return 0;
  return cloudStamp(usage.updatedAt) || Number(usage.checkedAt) || 0;
}

function cloudUsageIsStale(usage) {
  if (!usage) return false;
  if (usage.stale) return true;
  const stamp = cloudUsageStamp(usage);
  return !stamp || Date.now() - stamp > CLOUD_STALE_MS;
}

function cloudStaleNote(usage) {
  const stamp = cloudUsageStamp(usage);
  const when = stamp ? checkedAtText(new Date(stamp).toISOString()) : '';
  return when && when !== 'не проверялось' ? `последние данные, ${when}` : 'последние данные';
}

/* Доступ в панели — ровно два состояния: «Доступно» и «Ошибка».
   «Не проверялось» и время проверки не показываем; состояние берём из
   account.status и сводки /api/system. */
const ACCESS_STATES = {
  ok: { label: 'Доступно', tone: 'ok' },
  error: { label: 'Ошибка', tone: 'error' },
};

function systemNeedsAuth(account) {
  const systemCloud = system && system.cloud;
  return !!systemCloud && systemCloudMatchesAccount(account, systemCloud)
    && systemCloud.status === 'needs-auth';
}

function accountNeedsReauth(account) {
  return !!account && (account.status === 'needs-auth' || systemNeedsAuth(account));
}

function accountAccess(account) {
  if (!account) return ACCESS_STATES.error;
  if (accountNeedsReauth(account)) return ACCESS_STATES.error;
  if (account.status === 'ok') return ACCESS_STATES.ok;
  const systemCloud = system && system.cloud;
  if (systemCloudMatchesAccount(account, systemCloud) && systemCloud && systemCloud.status === 'ok') {
    return ACCESS_STATES.ok;
  }
  return ACCESS_STATES.error;
}

function accessPill(access) {
  const modifier = access.tone === 'ok' ? ' status-pill--ok' : ' status-pill--error';
  return `<span class="status-pill${modifier}">${access.label}</span>`;
}

/* Время последней проверки: «сегодня, 14:32» или дата для старых. */
function checkedAtText(value) {
  if (!value) return 'не проверялось';
  const date = new Date(value);
  if (Number.isNaN(date.getTime()) || date.getFullYear() < 2000) return 'не проверялось';
  const now = new Date();
  const sameDay = date.getFullYear() === now.getFullYear()
    && date.getMonth() === now.getMonth()
    && date.getDate() === now.getDate();
  const time = `${String(date.getHours()).padStart(2, '0')}:${String(date.getMinutes()).padStart(2, '0')}`;
  return sameDay ? `сегодня, ${time}` : (formatWhen(value) || 'не проверялось');
}

/* Свободное место сервера — в панели аккаунта и в шаге назначения (там же,
   где выбирается папка), а не отдельной ячейкой на главном. */
function serverSpaceText(root) {
  if (!root || !Number.isFinite(Number(root.free))) return '';
  const free = Math.max(0, Number(root.free));
  const total = Math.max(0, Number(root.total) || 0);
  return total > 0 ? `${humanBytes(free)} из ${humanBytes(total)}` : humanBytes(free);
}

function destinationPath() {
  const root = serverRoot();
  return displayPath(flowDest || state.downloads || (root && root.path) || '/downloads');
}

/* Главный экран: компактная карточка-вход в панель. Доступ и место живут
   в панели аккаунта, в карточке — только логин. */

function updateDriveOptions(picker, activeID) {
  const labels = state.accounts.map(drive => accountLabel(drive));
  const signature = JSON.stringify(state.accounts.map((drive, i) => [drive.id, labels[i]]));
  if (picker.dataset.signature !== signature) {
    const options = state.accounts.map((drive, index) => {
      const label = labels[index];
      const duplicate = labels.indexOf(label) !== labels.lastIndexOf(label);
      const option = new Option(duplicate ? label + ' · ' + (index + 1) : label, drive.id);
      option.dataset.i18nSkip = '';
      return option;
    });
    picker.replaceChildren(...options);
    picker.dataset.signature = signature;
  }
  picker.value = activeID;
}

/* Панель аккаунта: статичные узлы, поэтому busy и фокус не теряются при
   каждом обновлении состояния. */
function renderAccountPanel() {
  const login = $('#account-login');
  if (!login) return;
  const account = currentAccount();
  if (!account) return;
  const access = accountAccess(account);
  const needsAuth = accountNeedsReauth(account);
  if (needsAuth) cloudUsage = null;

  login.textContent = accountLogin(account) || account.name || 'Яндекс Диск';
  const status = $('#account-status');
  if (status) status.innerHTML = accessPill(access);
  /* Действие зависит от состояния: истёкший доступ лечится только повторным
     входом, остальные ошибки — проверкой доступа. */
  const probeLink = $('#account-probe');
  if (probeLink) probeLink.hidden = needsAuth || access.tone === 'ok';
  const reconnect = $('#account-reconnect');
  if (reconnect) reconnect.hidden = !needsAuth;

  const usage = cloudUsage;
  const stale = cloudUsageIsStale(usage);
  const short = cloudUsageShort(usage);
  const value = $('#account-disk-value');
  if (value) {
    value.textContent = short || '—';
    value.classList.toggle('is-stale', stale);
    value.title = usage ? usageText(usage) : '';
  }
  const bar = $('#account-disk-bar');
  if (bar) {
    const percent = usage && Number(usage.total) > 0
      ? Math.min(100, Math.round((Number(usage.used) / Number(usage.total)) * 100))
      : 0;
    bar.style.width = `${percent}%`;
  }
  const note = $('#account-disk-note');
  if (note) {
    let text = '';
    if (needsAuth) text = 'Войдите заново, чтобы увидеть занятое место.';
    else if (stale && short) text = cloudStaleNote(usage);
    else if (!short) text = 'Нажмите «Проверить», чтобы узнать занятое место.';
    note.textContent = text;
    note.hidden = !text;
    note.classList.toggle('is-stale', !!text && stale && short);
  }

  const root = serverRoot();
  const serverValue = $('#account-server-value');
  if (serverValue) {
    serverValue.textContent = serverSpaceText(root) || '—';
    serverValue.title = root && root.path ? `Свободно на сервере: ${root.path}` : '';
  }
  const serverNote = $('#account-server-note');
  if (serverNote) {
    serverNote.textContent = root && Number.isFinite(Number(root.free))
      ? `Папка назначения: ${destinationPath()}`
      : 'Свободное место на сервере неизвестно.';
  }
}

function renderAccount() {
  renderAccountPanel();
}

function setAccountProbeResult(kind, message) {
  const node = $('#account-probe-result');
  if (!node) return;
  node.textContent = message || '';
  node.hidden = !message;
  node.className = `account-probe-result${kind ? ` account-probe-result--${kind}` : ''}`;
}

/* --- cloud source selection ----------------------------------------------- */

/* Cloud folders of a job: the new sourcePaths list, or the path after the
   remote name for jobs recorded by older builds ("cf_x:/Фото"). */
function jobSourcePaths(job) {
  if (Array.isArray(job.sourcePaths) && job.sourcePaths.length) {
    return job.sourcePaths.map((value) => cloudApiPath(value)).filter(Boolean);
  }
  const source = String(job.source || '');
  const colon = source.indexOf(':');
  const raw = colon >= 0 ? source.slice(colon + 1) : source;
  const path = cloudApiPath(raw);
  return path ? [path] : [];
}

/* Отдельные файлы задания (появились вместе с выбором файлов на шаге 2). */
function jobSourceFiles(job) {
  return Array.isArray(job.sourceFiles)
    ? job.sourceFiles.map((value) => cloudApiPath(value)).filter(Boolean)
    : [];
}

/* «Папок: 2 · Отдельных файлов: 3» — одна подпись источника для проверки
   и итога. Имена папок и файлов сюда не попадают. */
function selectionLabel(folders, files) {
  const folderCount = Array.isArray(folders) ? folders.length : 0;
  const fileCount = Array.isArray(files) ? files.length : 0;
  if (!folderCount && !fileCount) return 'Весь Диск';
  if (folderCount && fileCount) return `Папок: ${folderCount} · Отдельных файлов: ${fileCount}`;
  if (folderCount) return `Папок: ${folderCount}`;
  return `Отдельных файлов: ${fileCount}`;
}

function flowSourcePaths() {
  return flowSourceAll ? [] : cloudSelection.slice();
}

function selectedSourcePayload() {
  return {
    sourcePaths: flowSourcePaths().sort(),
    sourceFiles: flowSourceFiles().sort(),
    ...(flowSourceAll && excludedFolders.length ? { excludedFolders: [...excludedFolders].sort() } : {}),
  };
}

function flowSourceFiles() {
  return flowSourceAll ? [] : cloudFileSelection.slice();
}

/* Selection belongs to one account: a new/disconnected cloud starts clean. */
function syncSelectionAccount() {
  const account = currentAccount();
  if (!flowSourceAll && !cloudSelection.length && !cloudFileSelection.length) {
    cloudSelectionAccount = account ? account.id : '';
    return;
  }
  if (!account || account.id !== cloudSelectionAccount) {
    cloudSelection = [];
    cloudFileSelection = [];
    excludedFolders = [];
    flowSourceAll = false;
    flowShowExisting = true;
    cloudSelectionAccount = account ? account.id : '';
    flowPreflight = {
      key: '', status: 'idle', data: null, error: null, seq: 0, controller: null, startedAt: 0,
    };
    resetExistingCache();
  }
}

/* --- home: cells ---------------------------------------------------------- */

/* Задания другого аккаунта не показываем и не останавливаем «за текущий»:
   после смены подключения старые задания могут ещё лежать в состоянии. */
function accountJobs() {
  const account = currentAccount();
  if (!account) return [];
  return state.jobs.filter(job => job.accountId === account.id || (!job.accountId && state.accounts.length === 1));
}

function activeJobs() {
  return accountJobs()
    .filter((job) => ACTIVE_STATUSES.includes(job.status))
    .sort((a, b) => {
      const order = { running: 0, stopping: 0, verifying: 1, queued: 2 };
      return (order[a.status] ?? 2) - (order[b.status] ?? 2);
    });
}

function percentOf(job) {
  const stats = job.stats || {};
  if (job.status === 'done') return 100;
  if (stats.totalBytes > 0) return Math.min(100, Math.round((stats.bytes / stats.totalBytes) * 100));
  return 0;
}

/* Процент только растёт: после продолжения rclone может прислать меньший
   знаменатель, и полоса не должна прыгать назад. «Замирание» допустимо. */
function shownPercent(job) {
  if (job.status === 'done') return 100;
  const fresh = percentOf(job);
  const floor = jobPercentFloor.get(job.id);
  const value = floor === undefined ? fresh : Math.max(fresh, floor);
  if (Number(job.stats && job.stats.totalBytes) > 0 || value > 0) jobPercentFloor.set(job.id, value);
  return value;
}

/* Сколько было скачано к началу текущей попытки. Сервер присылает байты уже
   кумулятивно, а это значение показывает, что первый свежий пакет пришёл. */
function jobBaseBytes(job) {
  return Math.max(0, Number(job.bytesBase) || 0);
}

/* Возобновлена ли задача: в этой сессии или прошлой попыткой, которую пережил
   сервер (тогда он хранит ненулевой bytesBase). */
function jobResumed(job) {
  return resumedJobs.has(job.id) || !!job.resumed || jobBaseBytes(job) > 0;
}

/* Свежая проверка: ручная могла быть выполнена после автоматической. */
function jobLatestCheck(job) {
  const manual = job && job.check;
  const auto = job && job.autoCheck;
  if (!manual) return auto || {};
  if (!auto) return manual;
  const manualAt = Date.parse(manual.checkedAt || '') || 0;
  const autoAt = Date.parse(auto.checkedAt || '') || 0;
  return manualAt >= autoAt ? manual : auto;
}

/* Движок ещё готовит запуск: задача в очереди, rclone сканирует облако или не
   отдал ещё ни одного нового байта. Скорости и ETA в это время нет. */
function jobPreparing(job) {
  if (job.status === 'queued') return true;
  if (job.status !== 'running') return false;
  const stats = job.stats || {};
  return !(Number(stats.elapsedTime) > 0) || !(Number(stats.bytes) > jobBaseBytes(job));
}

/* Подпись состояния карточки: во время подготовки движка скорость и ETA ещё
   ни о чём не говорят, поэтому показываем, что происходит. */
function jobStateText(job) {
  if (job.status === 'done') return 'Завершена';
  if (job.status === 'stopping') return statusOf(job)[0];
  if (PAUSED_STATUSES.includes(job.status)) return statusOf(job)[0];
  if (job.status === 'queued') return jobResumed(job) ? 'Продолжаем…' : 'Начинается';
  if (job.status === 'running' && jobPreparing(job)) return 'Проверяем, что уже скачано…';
  return jobMeta(job);
}

function jobSourceLabel(job) {
  const paths = jobSourcePaths(job);
  const files = jobSourceFiles(job);
  return selectionLabel(paths, files);
}

function jobMeta(job) {
  if (job.status === 'queued') return 'Ожидает запуска';
  if (job.status === 'verifying') return 'Проверяем целостность';
  const stats = job.stats || {};
  const parts = [];
  /* Пока rclone не знает общий объём, процент 0 % выглядит зависанием:
     честно говорим, что объём ещё считается. */
  if (job.status === 'running' && !(Number(stats.totalBytes) > 0)) parts.push('Считаем объём…');
  if (Number(stats.speed) > 0) parts.push(`${humanBytes(stats.speed)}/с`);
  if (Number(stats.eta) > 0) parts.push(`≈ ${humanEta(stats.eta)}`);

  return parts.join(' · ');
}

/* Неудачные файлы видны в «Сейчас»: не только копирование в буфер.
   Список ограничен по высоте и прокручивается внутри, длинные пути
   переносятся. */
function failureListMarkup(failures, failureCount) {
  if (!failureCount) return '';
  const items = failures.slice(0, 200);
  const list = items.length
    ? `<ul class="now-failure-list">${items.map((path) => `<li title="${escapeHtml(displayPath(path))}">${escapeHtml(displayPath(path))}</li>`).join('')}</ul>`
    : '<p class="now-failure-more">Список файлов недоступен.</p>';
  const more = failureCount > items.length
    ? `<p class="now-failure-more">Показаны первые ${items.length} из ${failureCount}.</p>`
    : '';
  return `
    <div class="now-failures">
      <p class="now-failures-text">Не скачались: ${failureCount}</p>
      ${list}
      ${more}
    </div>`;
}

/* Сумма в одной единице для пары «12,4 из 29,0 ГБ». */
function humanPair(used, total) {
  const units = ['Б', 'КБ', 'МБ', 'ГБ', 'ТБ'];
  let unit = 0;
  let base = Number(total) || 0;
  while (base >= 1024 && unit < units.length - 1) { base /= 1024; unit += 1; }
  const format = (value) => {
    const number = (Number(value) || 0) / (1024 ** unit);
    return number.toFixed(unit === 0 ? 0 : 1).replace('.', ',');
  };
  return `${format(used)} из ${format(total)}\u00A0${units[unit]}`;
}

/* «40 % · 12,4 из 29,0 ГБ» — прогресс карточки. У завершённой задачи полный
   объём: файлы на месте, разница — уже существовавшие файлы, которые rclone
   пропустил. */
function homeMarkup() {
  return `
    <section class="downloads">
      <div class="downloads-head" id="downloads-head" hidden>
        <h1 class="downloads-title">Загрузки</h1>
        <button class="downloads-add" id="flow-start-add" type="button" data-action="start-flow" aria-label="Новая загрузка" title="Новая загрузка">${icon('plus')}</button>
      </div>
      <section class="home-empty" id="home-empty" hidden>
        <button class="home-start btn btn--primary" id="flow-start" type="button" data-action="start-flow">${icon('plus')}Новая загрузка</button>
      </section>
      <div id="job-list" aria-label="Загрузки"></div>
      <section id="cell-now" class="cell cell--now" data-mode="idle" aria-labelledby="now-title"></section>
    </section>`;
}

function emptyMarkup() {
  return `
    <section class="plus-cell">
      <button class="plus-tile" type="button" data-action="connect" aria-label="Подключить диск">
        <span class="plus-icon" aria-hidden="true">${icon('plus')}</span>
        <span class="plus-title">Подключить диск</span>
      </button>
    </section>`;
}

function render() {
  const app = $('#app-view');
  if (!app || app.hidden) return;
  /* История задач вытесняется на сервере: кэш панели исчезнувшей задачи
     больше некому показать, а её таймер должен остановиться. */
  pruneJobFilesCache(state.jobs);
  renderHeader();
  const account = currentAccount();
  if ($('#folder-dialog').open && folder.accountID !== account?.id && !flowBusy) {
    forceCloseFolderDialog();
    resetFlowDraft();
  }
  const mode = account ? 'app' : 'empty';
  const add = $('#add-drive');
  if (add) add.hidden = true;
  if (homeMode !== mode) {
    homeMode = mode;
    const view = $('#home-view');
    view.className = mode === 'app' ? 'dashboard' : 'dashboard dashboard--empty';
    view.innerHTML = mode === 'app' ? homeMarkup() : emptyMarkup();
  }
  if (mode === 'app') {
    syncSelectionAccount();
    syncCloudUsageAccount();
    renderNow();
    ensureCloudUsage();
    renderAccount();
    if (focusStartAfterRender) {
      focusStartAfterRender = false;
      const button = visibleStartButton();
      if (button) button.focus({ preventScroll: true });
    }
  }
}

function visibleStartButton() {
  const add = $('#flow-start-add');
  if (add && add.getClientRects().length) return add;
  return $('#flow-start');
}

function renderNow() {
  const cell = $('#cell-now');
  const jobs = accountJobs();
  const visible = jobs.filter(job => ACTIVE_STATUSES.includes(job.status) ||
    PAUSED_STATUSES.includes(job.status) || (job.status === 'done' && !dismissedJobs.has(job.id)));
  renderJobList(visible);
  const head = $('#downloads-head');
  const empty = $('#home-empty');
  const list = $('#job-list');
  if (head) head.hidden = visible.length === 0;
  if (empty) empty.hidden = visible.length > 0;
  if (list) list.hidden = visible.length === 0;
  const needsAuth = currentAccount()?.status === 'needs-auth';
  const unknown = jobs.find(job => !KNOWN_JOB_STATUSES.has(job.status));
  if (cell) cell.hidden = !needsAuth && !unknown;
  if (!cell) return;
  if (cell.hidden) {
    cell.dataset.key = '';
    if (empty) empty.hidden = visible.length > 0;
    return;
  }
  if (empty) empty.hidden = true;
  const key = needsAuth ? 'auth' : 'unknown';
  if (cell.dataset.key === key) return;
  cell.dataset.key = key;
  cell.innerHTML = `<div class="now-row"><h2 class="now-title" id="now-title">${needsAuth ? 'Доступ к диску истёк' : 'Неизвестное состояние загрузки'}</h2>
    <button class="btn btn--secondary" type="button" data-action="${needsAuth ? 'reconnect' : 'refresh'}">${needsAuth ? 'Войти заново' : 'Обновить'}</button></div>`;
}

/* --- job status notifications -------------------------------------------- */

function suppressStatus(id, statuses) {
  const set = new Set(statuses);
  suppressed.set(id, set);
  return set;
}

function notifyJobStatus(job) {
  const skip = suppressed.get(job.id);
  if (skip && skip.has(job.status)) {
    skip.delete(job.status);
    if (!skip.size) suppressed.delete(job.id);
    return;
  }
  if (job.status === 'running' || job.status === 'stopping' || job.status === 'verifying' || job.status === 'queued') {
    announce('{status}: {source}', {
      status: window.CloudFerryI18n ? window.CloudFerryI18n.translate(statusOf(job)[0]) : statusOf(job)[0],
      source: translateSourceLabel(jobSourceLabel(job)),
    });
    return;
  }
  if (job.status === 'done') {
    /* Тост объявляет себя через #live — второго announce не нужно. */
    showToast({ type: 'ok', title: 'Скачивание завершено', message: `${jobSourceLabel(job)} · ${displayPath(job.dest)}` + (job.warning ? `. ${job.warning}` : '') });
    return;
  }
  if (job.status === 'partial') {
    const check = jobLatestCheck(job);
    const differs = Number(check.differ) > 0;
    const message = `${jobSourceLabel(job)} · ${displayPath(job.dest)}` +
      (job.errorAdvice ? `. ${job.errorAdvice}` : '');
    showToast({
      type: 'warn', id: `job-${job.id}`,
      title: 'Завершено с пропусками',
      message,
      action: differs
        ? { label: 'Другая папка', onClick: () => chooseResumeDestination(job, null) }
        : { label: 'Повторить', onClick: () => resumeJob(job.id, null) },
    });
    return;
  }
  if (job.status === 'failed') {
    showToast({
      type: 'error', id: `job-${job.id}`,
      title: job.errorTitle || 'Скачивание не завершено',
      message: `${jobSourceLabel(job)} · ${displayPath(job.dest)}. ${job.errorAdvice || 'Проверьте место на сервере и повторите.'}`,
      userData: jobToastUserData(job),
      action: { label: 'Повторить', onClick: () => resumeJob(job.id, null) },
    });
    return;
  }
  if (job.status === 'interrupted' || job.status === 'canceled') {
    showToast({
      type: 'warn', id: `job-${job.id}`,
      title: 'Скачивание приостановлено',
      message: `${jobSourceLabel(job)} · ${displayPath(job.dest)}. Продолжите — скачанные файлы не будут скачаны снова.`,
      userData: jobToastUserData(job),
      action: { label: 'Продолжить', onClick: () => resumeJob(job.id, null) },
    });
  }
}

function syncJobNotifications() {
  const next = new Map();
  for (const job of state.jobs) next.set(job.id, job.status);
  if (!lastStatuses) { lastStatuses = next; return; }
  for (const job of state.jobs) {
    if (!lastStatuses.has(job.id)) continue;
    if (lastStatuses.get(job.id) === job.status) continue;
    notifyJobStatus(job);
  }
  lastStatuses = next;
}

/* --- actions -------------------------------------------------------------- */

async function stopJob(id, trigger) {
  const busyKey = `stop:${id}`;
  if (jobActionBusy.has(busyKey)) return;
  jobActionBusy.add(busyKey);
  setBusy(trigger, true);
  let data = null;
  let failed = null;
  try {
    data = await api(`/api/jobs/${encodeURIComponent(id)}/stop`, { method: 'POST', timeout: API_TIMEOUT.mutate });
  } catch (error) {
    failed = error;
  } finally {
    jobActionBusy.delete(busyKey);
    if (trigger && trigger.isConnected) setBusy(trigger, false);
  }
  if (failed) {
    const skip = suppressed.get(id);
    if (skip) skip.clear();
    throw failed;
  }
  /* Ответ 200 — операция подтверждена. Запись может остаться stopping:
     движок подтвердит остановку позже, и опрос доведёт её до canceled,
     partial или done. Ниже только обновление UI: его сбой не превращается
     в «не удалось приостановить». */
  const status = String((data && data.status) || '');
  const job = state.jobs.find((item) => item.id === id);
  const detail = job ? `${jobSourceLabel(job)} · ${displayPath(job.dest)}` : '';
  if (status === 'stopping') {
    suppressStatus(id, ['stopping']);
    showToast({ type: 'warn', title: 'Останавливаем…', message: detail, persistent: false });
  } else if (status === 'canceled' || status === 'interrupted') {
    suppressStatus(id, ['canceled', 'interrupted']);
    showToast({ type: 'warn', id: `job-${id}`, title: 'Скачивание приостановлено', message: detail });
  } else if (data.warning) {
    showToast({ type: 'warn', title: 'Скачивание приостанавливается', message: data.warning });
  }
  await refreshAfterAction();
}

async function resumeJob(id, trigger, destination = '') {
  const busyKey = `resume:${id}`;
  if (jobActionBusy.has(busyKey)) return;
  jobActionBusy.add(busyKey);
  setBusy(trigger, true);
  let failed = null;
  try {
    await api(`/api/jobs/${encodeURIComponent(id)}/resume`, {
      method: 'POST', timeout: API_TIMEOUT.mutate,
      ...(destination ? { body: JSON.stringify({ destPath: destination }) } : {}),
    });
  } catch (error) {
    failed = error;
  } finally {
    jobActionBusy.delete(busyKey);
    if (trigger && trigger.isConnected) setBusy(trigger, false);
  }
  if (failed) throw failed;
  /* Карточка сразу говорит «Продолжаем…», а не «Начинается», и держит
     процент, показанный до паузы, пока не придёт первый свежий пакет. */
  const job = state.jobs.find((item) => item.id === id);
  resumedJobs.add(id);
  if (job && destination && destination !== job.dest) {
    jobPercentFloor.delete(id);
  } else if (job) {
    jobPercentFloor.set(id, Math.max(jobPercentFloor.get(id) || 0, shownPercent(job)));
  }
  showToast({
    type: 'ok', title: 'Скачивание продолжено',
    message: destination ? displayPath(destination) : '',
  });
  await refreshAfterAction();
}

function chooseResumeDestination(job, trigger) {
  folder = folderSession('flow-dest', trigger);
  folder.resumeID = job.id;
  folder.path = job.dest;
  $('#folder-dialog').showModal();
  showFlowStep('flow-dest');
}

async function resumeInFolder() {
  if (flowBusy) return;
  const id = folder.resumeID;
  const path = folder.path;
  flowBusy = true;
  folder.alert = '';
  renderFlowFooter();
  try {
    await resumeJob(id, null, path);
    forceCloseFolderDialog();
  } catch (error) {
    setFlowAlert(serverMessage(error));
  } finally {
    flowBusy = false;
    renderFlowFooter();
  }
}

async function copyText(text) {
  if (navigator.clipboard && navigator.clipboard.writeText) {
    try { await navigator.clipboard.writeText(text); return; }
    catch { /* fall back to a selection copy */ }
  }
  const area = document.createElement('textarea');
  area.value = text;
  area.setAttribute('readonly', '');
  area.style.position = 'fixed';
  area.style.opacity = '0';
  document.body.append(area);
  area.select();
  const copied = document.execCommand && document.execCommand('copy');
  area.remove();
  if (!copied) throw new Error('copy failed');
}

async function copyFailures(id, trigger) {
  const job = state.jobs.find((item) => item.id === id);
  if (!job || isBusyControl(trigger)) return;
  const failures = Array.isArray(job.failures) ? job.failures.filter(Boolean) : [];
  const count = Math.max(0, Number(job.failureCount) || failures.length);
  const text = failures.length ? failures.map(displayPath).join('\n') : `Не скачались: ${count}`;
  setBusy(trigger, true);
  try {
    await copyText(text);
    showToast({
      type: 'ok', title: 'Список скопирован',
      message: failures.length ? `Не скачались: ${count}` : `Файлов в списке: ${count}`,
    });
  } catch {
    showToast({
      type: 'error', title: 'Не удалось скопировать',
      message: 'Попробуйте ещё раз.',
      action: { label: 'Повторить', onClick: () => copyFailures(id, null) },
    });
  } finally {
    if (trigger && trigger.isConnected) setBusy(trigger, false);
  }
}

/* --- «Новое скачивание»: один диалог, три шага ---------------------------- */

/* Шаги диалога: короткий заголовок и номер для «N из 3». Название операции
   «Новое скачивание» показывается в шапке один раз. Контекст setup — тот же
   диалог в роли пикера папки в мастере, поэтому там номера нет. */
const FLOW_STEPS = {
  'flow-dest': { step: 1, title: 'Куда сохранить' },
  'flow-source': { step: 2, title: 'Что скачать' },
  'flow-review': { step: 3, title: 'Сохранить на Umbrel' },
};
/* Сколько ждём оценку, прежде чем честно сказать «Оценка ещё идёт». */
const ESTIMATE_SLOW_MS = 20000;
let reviewWaitTimer = 0;
/* /files отдаёт максимум 200 файлов; count — размер ответа, не всего списка. */
const CLOUD_FILES_LIMIT = 200;
/* «+N» на шаге 3 раскрывает остальные чипы выбора. */
let reviewShowAll = false;

/* Голосовые уведомления внутри диалога: #live снаружи модального окна inert,
   поэтому готовый объём и лимиты идут в live-region самого диалога. */
function flowAnnounce(text, values) {
  const node = $('#flow-live');
  const value = String(values ? translateTemplate(text, values) : translateTemplate(text)).trim();
  if (!node || !value) return;
  if (node.textContent === value) {
    node.textContent = '';
    requestAnimationFrame(() => { node.textContent = value; });
    return;
  }
  node.textContent = value;
}

/* --- сессия диалога -------------------------------------------------------- */

function folderSession(context, opener) {
  return {
    accountID: currentAccount()?.id || '',
    context,
    target: context === 'flow-source' ? 'cloud' : 'server',
    path: '',
    parent: null,
    roots: [],
    entries: [],
    loaded: false,
    free: null,
    total: null,
    writable: true,
    loading: false,
    error: null,
    opener: opener || null,
    createOpen: false,
    createBusy: false,
    createUnavailable: folderCreateUnavailable,
    all: false,
    showExisting: true,
    excluded: [],
    confirmPath: '',
    confirmFocus: false,
    expanded: new Set(),
    nodes: new Map(),
    selected: [],
    selectedFiles: [],
    alert: '',
    status: '',
    keepVisiblePath: '',
    treeScroll: 0,
    filePanelPath: '',
    files: new Map(),
    filesInflight: new Map(),
    existingPending: new Set(),
    existingFailed: new Set(),
    existingError: '',
    existingDest: '',
    finished: false,
  };
}

function initialDestinationPath() {
  const raw = String(flowDest || state.downloads || '/downloads').trim();
  return raw.startsWith('/') ? raw : `/${raw}`;
}

/* Сброс черновика — только после успешного старта и при смене аккаунта.
   Закрытие X черновик не очищает: повторный вход начинается с шага 1. */
function resetFlowDraft() {
  excludedFolders = [];

  flowSourceAll = false;
  flowShowExisting = true;
  flowDest = '';
  flowBusy = false;
  flowEditing = '';
  flowLaunchToken = '';
  flowLaunchKey = '';
  reviewShowAll = false;
  clearTimeout(reviewWaitTimer);
  cloudSelection = [];
  cloudFileSelection = [];
  const account = currentAccount();
  cloudSelectionAccount = account ? account.id : '';
  flowPreflight = { key: '', status: 'idle', data: null, error: null, seq: 0, controller: null, startedAt: 0 };
  resetExistingCache();
  folder = folderSession('flow-dest', null);
}

/* --- запуск флоу ----------------------------------------------------------- */

function openFlowStart(trigger) {
  const account = currentAccount();
  if (!account) return;
  if (account.status === 'needs-auth') {
    showToast({
      type: 'warn', title: 'Нужно войти заново',
      message: 'Доступ к облаку истёк — войдите и повторите скачивание.',
      action: { label: 'Войти заново', onClick: () => { location.hash = '#/setup'; } },
    });
    return;
  }
  flowOpener = trigger instanceof HTMLElement ? trigger : visibleStartButton();

  /* Новый вход: уже скачанные папки видны. Ответы проверки сбрасываем,
     назначение и выбор папок/файлов остаются в памяти страницы. */
  flowShowExisting = true;
  flowEditing = '';
  resetExistingCache();
  folder = folderSession('flow-dest', flowOpener);
  folder.path = flowDest || initialDestinationPath();
  folder.selected = cloudSelection.slice();
  folder.selectedFiles = cloudFileSelection.slice();
  folder.excluded = excludedFolders.slice();
  folder.all = !!flowSourceAll;
  const dialog = $('#folder-dialog');
  if (dialog && !dialog.open) dialog.showModal();
  flowDest = folder.path;
  showFlowStep('flow-source');
}

/* --- переключение шагов ---------------------------------------------------- */

function showFlowStep(context) {
  if (folder.context === 'flow-review' && context !== folder.context) cancelPreflight();
  folder.context = context;
  folder.target = context === 'flow-source' ? 'cloud' : 'server';

  folder.confirmPath = '';
  folder.confirmFocus = false;
  folder.status = '';
  const info = FLOW_STEPS[context] || FLOW_STEPS['flow-dest'];


  if (context === 'flow-dest') {
    updateFlowChrome();
    renderDestinationView();
    renderFlowFooter();
    if (!folder.loaded && !folder.loading && !folder.error) loadFolder(folder.path || initialDestinationPath(), false);
  } else if (context === 'flow-source') {
    updateFlowChrome();
    folder.selected = folder.selected.length ? folder.selected : cloudSelection.slice();
    folder.selectedFiles = folder.selectedFiles.length ? folder.selectedFiles : cloudFileSelection.slice();
    folder.excluded = excludedFolders.slice();
    folder.all = !!flowSourceAll;
    folder.showExisting = !!flowShowExisting;
    if (!folder.existingDest) folder.existingDest = flowDest;
    renderFlow();
    if (cloudFilesAvailable() && !folder.files.has('')) {
      folder.files.set('', { status: 'loading', files: [], limit: CLOUD_FILES_LIMIT });
      requestCloudFiles('');
    }
    const root = folder.nodes.get('');
    if (!root || (!root.loaded && !root.loading)) loadCloudNode('');
    else {
      syncExistingDestination();
      requestExistingForLoadedLevels();
    }
    const tree = $('#flow-source-tree');
    if (tree) tree.scrollTop = folder.treeScroll || 0;
    flowAnnounce('Что скачать');
  } else if (context === 'flow-review') {
    const key = flowPreflightKey();
    if (flowPreflight.key !== key) {
      cancelPreflight();
      flowPreflight = { key, status: 'idle', data: null, error: null, seq: 0, controller: null, startedAt: 0 };
    }
    renderFlow();
    /* Кэш ready-ответа не должен скрывать, что папка уже изменилась: новый
       вход на шаг проверки всегда перепроверяет назначение. */
    ensurePreflight({ recheck: true });
    flowAnnounce('Перед скачиванием');
  } else {
    renderFlow();
  }

  /* Каждый шаг начинается сверху: прокрутка прошлого шага не переносится. */
  const content = $('#flow-content');
  if (content) content.scrollTop = 0;
  /* Фокус — на коротком заголовке шага, а не на названии операции. */
  const heading = $('#flow-title');
  if (heading) heading.focus({ preventScroll: true });
}

/* --- каркас: шапка, секции, футер ----------------------------------------- */

function updateFlowChrome() {
  const context = folder.context || 'flow-dest';
  const info = FLOW_STEPS[context] || FLOW_STEPS['flow-dest'];
  const title = $('#flow-title');
  const stepTitle = $('#flow-step-title');
  const stepHead = $('#flow-step-head');
  const foot = $('#flow-foot');
  const dialog = $('#folder-dialog');
  if (title) title.textContent = info.title;
  if (stepHead) stepHead.hidden = true;
  if (stepTitle) stepTitle.textContent = info.title;
  for (const number of [1, 2, 3]) {
    const section = document.getElementById(`flow-step-${number}`);
    if (section) section.hidden = number !== (info.step || 1);
  }
  if (foot) foot.dataset.context = context;
  if (dialog) {
    dialog.dataset.context = context;
    dialog.dataset.step = info.step ? String(info.step) : '';
    dialog.removeAttribute('aria-describedby');
  }
}

function renderFlow() {
  updateFlowChrome();
  const context = folder.context;
  if (context === 'flow-source') {
    renderSourceBar();
    renderSourceTree();
  } else if (context === 'flow-review') {
    renderReview();
  } else {
    renderDestinationView();
  }
  renderFlowFooter();
  const dialog = $('#folder-dialog');
  if (dialog) {
    if (folder.loading) dialog.setAttribute('aria-busy', 'true');
    else dialog.removeAttribute('aria-busy');
  }
}

function selectedFolderRoots() {
  return folder.selected.slice().sort();
}

function selectedFileItems() {
  return folder.selectedFiles.slice().sort();
}

function setFlowAlert(message) {
  folder.alert = message || '';
  renderFlowFooter();
  if (message) flowAnnounce(message);
}

/* Пустой выбор — не ошибка: кнопка проверки просто недоступна. */
function flowSelectionEmpty() {
  return !folder.all && !folder.selected.length && !folder.selectedFiles.length;
}

function renderFlowFooter() {
  const context = folder.context || 'flow-dest';
  const back = $('#folder-back');
  const primary = $('#folder-choose');
  const noteNode = $('#flow-foot-note');
  const noteValue = $('#flow-foot-note-text');
  if (!back || !primary) return;
  let noteText = '';
  let noteTone = '';
  back.textContent = 'Назад';
  if (context === 'flow-dest') {
    back.hidden = flowEditing !== 'dest';
    back.disabled = false;
    primary.textContent = flowEditing === 'dest' ? 'Сохранить папку' : 'Выбрать эту папку';
    primary.disabled = flowBusy || !!folder.loading || !!folder.error || !folder.path || folder.writable === false;
    if (folder.resumeID) {
      primary.textContent = 'Продолжить здесь';
      noteText = folder.alert || 'Ранее скачанные файлы останутся в прежней папке.';
    }
    if (folder.writable === false) noteText = 'Папка только для чтения. Выберите другую.';
  } else if (context === 'flow-source') {
    back.hidden = flowEditing !== 'source';
    back.disabled = false;
    primary.textContent = 'Далее';
    primary.disabled = folderBusy() || flowSelectionEmpty();
    noteText = folder.alert || '';
    noteTone = folder.alert ? 'alert' : '';
  } else if (context === 'flow-review') {
    back.hidden = false;
    back.disabled = flowBusy;
    const nofit = flowPreflight.status === 'ready'
      && flowPreflight.data
      && flowPreflight.data.fits === false;
    primary.textContent = 'Скачать';
    primary.disabled = flowBusy || nofit || destinationInUse(flowDest);
    noteText = folder.status || '';
    noteTone = folder.status ? 'status' : '';
  }
  /* Зона над кнопками на шаге выбора зарезервирована под лимит: футер не
     прыгает, а сообщение не теряется среди строк. */
  if (noteNode) {
    noteNode.hidden = !noteText;
    noteNode.dataset.empty = noteText ? 'false' : 'true';
    noteNode.classList.toggle('flow-foot-note--status', noteTone === 'status');
  }
  if (noteValue) noteValue.textContent = noteText;
}

/* --- шаг 1: куда сохранить ------------------------------------------------- */

function folderRootPath() {
  return folder.roots && folder.roots[0] ? String(folder.roots[0]) : (state.downloads || '/downloads');
}

function joinServerPath(base, name) {
  const clean = String(base || '/').replace(/\/+$/, '');
  return clean ? `${clean}/${name}` : `/${name}`;
}

function normFolderEntryPath(entryPath, name) {
  if (entryPath) return String(entryPath);
  return joinServerPath(folder.path || folderRootPath(), name);
}

function normalizeCloudDirs(list, base) {
  const dirs = [];
  for (const entry of Array.isArray(list) ? list : []) {
    if (!entry || (!entry.name && !entry.path)) continue;
    const name = String(entry.name || shortPath(entry.path) || 'Папка');
    const raw = entry.path != null && entry.path !== ''
      ? entry.path
      : (base ? `${base}/${name}` : name);
    const cloudPath = cloudApiPath(raw);
    if (cloudPath) dirs.push({ name, path: cloudPath });
  }
  return dirs;
}

function skeletonMarkup(rows = 4) {
  return `<div class="skeleton-lines" aria-hidden="true">${'<span></span>'.repeat(Math.max(1, rows))}</div>`;
}

function loadingState(text, rows = 4) {
  return `<div class="folder-state" role="status" aria-busy="true"><p>${escapeHtml(text)}</p>${skeletonMarkup(rows)}</div>`;
}

function folderErrorState(title, detail, retryAttribute) {
  return `<div class="folder-state folder-state--error">
    ${icon('warning', 'folder-state-icon')}
    <p class="folder-state-title">${escapeHtml(title)}</p>
    ${detail ? `<p class="folder-detail">${escapeHtml(detail)}</p>` : ''}
    <button class="btn btn--secondary btn--sm" type="button" ${retryAttribute}>Повторить</button>
  </div>`;
}

function captureFocusSelector(scope) {
  const active = document.activeElement;
  if (!active || !scope || !scope.contains(active) || !active.matches) return '';
  if (active.matches('[data-folder-path]')) return `[data-folder-path="${cssEscape(active.dataset.folderPath || '')}"]`;
  if (active.matches('[data-folder-retry]')) return '[data-folder-retry]';
  return '';
}

function restoreFocus(scope, selector) {
  if (!selector || !scope) return;
  const target = scope.querySelector(selector);
  if (target && !target.disabled) target.focus({ preventScroll: true });
}

function renderDestinationView() {
  const up = $('#folder-up');
  const path = $('#folder-path');
  const body = $('#flow-dest-body');
  if (path) {
    const value = displayPath(folder.path || '');
    path.textContent = value;
    path.title = value;
  }
  if (up) {
    const atRoot = folder.parent == null || !!folder.loading;
    if (atRoot) up.setAttribute('aria-disabled', 'true');
    else up.removeAttribute('aria-disabled');
  }
  if (body) {
    const focusSelector = captureFocusSelector(body);
    if (folder.loading) {
      body.innerHTML = loadingState('Загружаем папки…', 4);
    } else if (folder.error) {
      body.innerHTML = folderErrorState('Не удалось открыть папку', serverMessage(folder.error), 'data-folder-retry');
    } else if (!folder.entries.length) {
      body.innerHTML = `<div class="folder-state folder-state--empty">
        <p class="folder-state-title">В этой папке нет подпапок</p>
        <p class="folder-detail">Сюда можно сохранить файлы или создать новую папку.</p>
      </div>`;
    } else {
      body.innerHTML = `<div class="folder-list">${folder.entries.map((entry) => {
        const rawName = String(entry.name || shortPath(entry.path) || 'Папка');
        const itemPath = normFolderEntryPath(entry.path, rawName);
        return `<button class="folder-row" type="button" data-folder-path="${escapeHtml(itemPath)}">
          ${icon('folder')}
          <span class="folder-row-name" title="${escapeHtml(displayPath(itemPath))}">${escapeHtml(displayPath(rawName))}</span>
          ${icon('chevron', 'folder-row-chevron')}
        </button>`;
      }).join('')}</div>`;
    }
    restoreFocus(body, focusSelector);
  }
  updateFolderCreateUI();
}

async function loadFolder(path, focusAfter) {
  if (folder.target === 'cloud') return;
  const token = ++folderToken;
  folder.path = path;
  folder.loaded = false;
  folder.loading = true;
  folder.error = null;
  renderFlow();
  try {
    const data = await api(`/api/fs/folders?path=${encodeURIComponent(path)}`, { timeout: API_TIMEOUT.folders });
    if (token !== folderToken) return;
    folder.path = String(data.path != null ? data.path : path);
    folder.parent = data.parent != null ? String(data.parent) : null;
    folder.roots = Array.isArray(data.roots) ? data.roots.map(String) : [];
    folder.entries = Array.isArray(data.entries)
      ? data.entries.filter((entry) => entry && (entry.name || entry.path))
      : [];
    folder.free = data.free != null && Number.isFinite(Number(data.free)) ? Number(data.free) : null;
    folder.total = data.total != null && Number.isFinite(Number(data.total)) ? Number(data.total) : null;
    folder.writable = data.writable !== false;
    folder.error = null;
    folder.loaded = true;
  } catch (error) {
    if (token !== folderToken) return;
    folder.error = error;
    folder.loaded = false;
  } finally {
    if (token === folderToken) {
      folder.loading = false;
      renderFlow();
      if (focusAfter) focusFolderContent();
    }
  }
}

function navigateUp() {
  if (folder.loading) return;
  if (folder.parent != null) {
    loadFolder(folder.parent, true);
    return;
  }
  const root = folderRootPath().replace(/\/+$/, '');
  const current = displayPath(folder.path).replace(/\/+$/, '');
  if (root && current.startsWith(`${root}/`)) {
    const relative = current.slice(root.length + 1);
    const index = relative.lastIndexOf('/');
    loadFolder(index >= 0 ? `${root}/${relative.slice(0, index)}` : root, true);
  }
}

function folderNavigate(path) {
  if (folder.loading) return;
  loadFolder(path, true);
}

function focusFolderContent() {
  if (folder.target === 'cloud' ? folderBusy() : folder.loading) return;
  const scope = folder.context === 'flow-source' ? $('#flow-source-tree') : $('#flow-dest-body');
  const target = (scope && (scope.querySelector('.folder-row')
    || scope.querySelector('.folder-check:not([disabled])')
    || scope.querySelector('.folder-node-main')))
    || $('#folder-path')
    || $('#folder-choose');
  if (target && typeof target.focus === 'function' && !target.disabled) target.focus({ preventScroll: true });
}

/* --- создание папки на сервере -------------------------------------------- */

function folderCreateAvailable() {
  return folder.target === 'server'
    && !folder.createUnavailable
    && !folder.error
    && folder.writable !== false;
}

function updateFolderCreateUI() {
  const trigger = $('#folder-create');
  const panel = $('#folder-create-panel');
  if (!trigger || !panel) return;
  const available = folderCreateAvailable();
  if (!available && folder.createOpen && !folder.createBusy) {
    folder.createOpen = false;
    clearFolderCreateError();
  }
  trigger.hidden = !available || folder.createOpen;
  panel.hidden = !(available && folder.createOpen);
  if (!available) return;
  trigger.disabled = !!folder.loading || folder.createBusy;
  if (!folder.createOpen) return;
  const input = document.getElementById('folder-new-name');
  const submit = $('#folder-create-submit');
  const cancel = $('#folder-create-cancel');
  if (input) input.disabled = folder.createBusy;
  if (submit) setBusy(submit, folder.createBusy);
  if (cancel) cancel.disabled = folder.createBusy;
}

function clearFolderCreateError() {
  const input = document.getElementById('folder-new-name');
  const node = document.getElementById('folder-create-error');
  if (input) {
    input.removeAttribute('aria-invalid');
    input.removeAttribute('aria-describedby');
  }
  if (node) { node.hidden = true; node.textContent = ''; }
}

function setFolderCreateError(message) {
  const input = document.getElementById('folder-new-name');
  const node = document.getElementById('folder-create-error');
  if (input) {
    input.setAttribute('aria-invalid', 'true');
    if (message) input.setAttribute('aria-describedby', 'folder-create-error');
    else input.removeAttribute('aria-describedby');
  }
  if (node) {
    node.textContent = message || '';
    node.hidden = !message;
  }
}

/* Название — ровно одна папка: без разделителей пути, «.»/«..» и пустоты. */
function validateFolderName(value) {
  const name = String(value || '').trim();
  if (!name) return 'Введите название папки';
  if (name === '.' || name === '..') return 'Название не может быть «.» или «..»';
  if (/[\\/]/.test(name)) return 'В названии не может быть «/» или «\\»';
  if (/[\u0000-\u001f]/.test(name)) return 'В названии есть недопустимые символы';
  if (name.length > 255) return 'Название длиннее 255 символов';
  return '';
}

function openFolderCreate() {
  if (!folderCreateAvailable() || folder.createBusy) return;
  folder.createOpen = true;
  clearFolderCreateError();
  updateFolderCreateUI();
  const input = document.getElementById('folder-new-name');
  if (input) {
    input.value = '';
    input.focus({ preventScroll: true });
  }
}

function closeFolderCreate(restoreFocus = true) {
  if (folder.createBusy) return;
  folder.createOpen = false;
  clearFolderCreateError();
  updateFolderCreateUI();
  if (!restoreFocus) return;
  const trigger = $('#folder-create');
  if (trigger && !trigger.hidden) trigger.focus({ preventScroll: true });
  else focusFolderContent();
}

async function createFolder() {
  if (!folderCreateAvailable() || folder.createBusy) return;
  const input = document.getElementById('folder-new-name');
  const raw = input ? input.value : '';
  const invalid = validateFolderName(raw);
  if (invalid) {
    setFolderCreateError(invalid);
    if (input) input.focus({ preventScroll: true });
    return;
  }
  const name = String(raw).trim();
  const target = joinServerPath(folder.path || folderRootPath(), name);
  clearFolderCreateError();
  folder.createBusy = true;
  updateFolderCreateUI();
  try {
    const data = await api('/api/fs/dirs', {
      method: 'POST',
      timeout: API_TIMEOUT.mutate,
      body: JSON.stringify({ path: target }),
    });
    const created = data && data.path ? String(data.path) : target;
    folder.createBusy = false;
    folder.createOpen = false;
    await loadFolder(created, false);
    updateFolderCreateUI();
    showToast({ type: 'ok', title: `Папка «${name}» создана`, message: 'Можно сохранить файлы сюда.' });
    /* После создания сразу предлагаем подтвердить папку, а не оставляем
       фокус на текстовом пути: следующее действие — «Выбрать эту папку». */
    const primary = $('#folder-choose');
    const path = $('#folder-path');
    if (primary && !primary.disabled) primary.focus({ preventScroll: true });
    else if (path) path.focus({ preventScroll: true });
  } catch (error) {
    folder.createBusy = false;
    if (error && (error.status === 404 || error.status === 405)) {
      folderCreateUnavailable = true;
      folder.createUnavailable = true;
      folder.createOpen = false;
      updateFolderCreateUI();
      return;
    }
    updateFolderCreateUI();
    setFolderCreateError(error && error.status === 409 ? 'Папка с таким именем уже есть' : friendlyError(error));
    const field = document.getElementById('folder-new-name');
    if (field) field.focus({ preventScroll: true });
  }
}

/* --- шаг 2: что скачать ---------------------------------------------------- */

function cloudFilesAvailable() {
  return !cloudFilesUnavailable;
}

function folderBusy() {
  const root = folder.nodes.get('');
  return !root || root.loading;
}

function childrenId(path) {
  return `folder-children-${encodeURIComponent(path)}`;
}

function filesPanelId(path) {
  return `folder-files-${encodeURIComponent(path)}`;
}

function tagId(path) {
  return `folder-tag-${encodeURIComponent(path)}`;
}

function wholeDiskLabel(excluded) {
  return excluded.length ? 'Весь диск, кроме ' + excluded.map(path => '«' + path + '»').join(', ') : 'Весь диск';
}

function folderCovered(path) {
  return !folder.all && folder.selected.some((ancestor) => ancestor !== path && path.startsWith(`${ancestor}/`));
}

function folderNodeChecked(path) {
  if (folder.all) return !folder.excluded.some(root => path === root || path.startsWith(root + '/'));
  if (folder.selected.includes(path)) return true;
  return folderCovered(path);
}

function selectedFilesUnder(path) {
  return folder.selectedFiles.filter((file) => file.startsWith(`${path}/`)).length;
}

function descendantFolderSelected(path) {
  return folder.selected.some((selected) => selected.startsWith(`${path}/`));
}

function folderIsIndeterminate(path) {
  if (folder.all) return folder.excluded.some(root => root.startsWith(path + '/'));
  if (folderCovered(path) || folderNodeChecked(path)) return false;
  return descendantFolderSelected(path) || selectedFilesUnder(path) > 0;
}

/* Тег — только факт с сервера. Обещания «будет перекачано» нет: правило
   пропуска/перезаписи существующих файлов задаёт сервер. */
function folderTagMarkup(path, entry) {
  if (!entry) return '';
  const id = tagId(path);
  const tag = (modifier, text) => `<span class="folder-tag folder-tag--${modifier}" id="${escapeHtml(id)}">${text}</span>`;
  if (folderCovered(path)) return tag('covered', 'Входит в выбранную папку');
  if (entry.exists && entry.entries > 0) return tag('done', 'Есть на сервере');
  if (entry.exists) return tag('empty', 'Пустая папка на сервере');
  return '';
}

function folderAriaLabel(path, name, options) {
  const { covered } = options;
  if (folder.all) return name;
  if (covered) return `Папка «${name}» — входит в выбранную папку`;
  if (folderIsIndeterminate(path)) return `Папка «${name}»: часть содержимого выбрана. Выбрать всю папку`;
  return `Скачать папку «${name}»`;
}

function folderConfirmMarkup(path, name) {
  return `<div class="folder-confirm" role="group" aria-label="Выбрать всю папку?">
    <p class="folder-confirm-text">Выбрать всю папку «${escapeHtml(name)}»?</p>
    <div class="folder-confirm-actions">
      <button class="btn btn--secondary btn--sm" type="button" data-confirm-folder="${escapeHtml(path)}">Выбрать всю</button>
      <button class="btn btn--quiet btn--sm" type="button" data-confirm-cancel="${escapeHtml(path)}">Отмена</button>
    </div>
  </div>`;
}

function cloudNodeMarkup(path, depth) {
  const name = displayPath(shortPath(path) || path);
  const entry = existingEntry(path);
  const downloaded = existingIsDownloaded(entry);
  const covered = folderCovered(path);
  const indeterminate = folderIsIndeterminate(path);
  const checked = folderNodeChecked(path) && !indeterminate;
  const disabled = covered || (folder.all && folder.excluded.some(root => path.startsWith(root + '/')));
  const expanded = folder.expanded.has(path);
  const node = folder.nodes.get(path);
  const canExpand = !node || !node.loaded || (node.dirs && node.dirs.length > 0);
  const tag = folder.all && !folder.showExisting ? '' : folderTagMarkup(path, entry);
  const describedBy = tag ? tagId(path) : '';
  /* Фильтр меняет только видимость. Выбранное и сфокусированное не прячем,
     иначе строка исчезает из-под курсора и фокус уходит на body. */
  const keep = !!folder.keepVisiblePath
    && (path === folder.keepVisiblePath || folder.keepVisiblePath.startsWith(`${path}/`));
  const hiddenByFilter = downloaded && !folder.all && !folder.showExisting && !checked && !indeterminate && !keep;
  const expandButton = (canExpand || expanded)
    ? `<button class="folder-expand" type="button" data-expand="${escapeHtml(path)}" aria-expanded="${expanded}"${expanded ? ` aria-controls="${escapeHtml(childrenId(path))}"` : ''} aria-label="${expanded ? 'Скрыть папки внутри' : 'Показать папки внутри'} «${escapeHtml(name)}»">${icon('chevron')}</button>`
    : '';
  const filesOpen = folder.filePanelPath === path;
  const filesButton = !folder.all && cloudFilesAvailable()
    ? `<button class="folder-files-toggle" type="button" data-preview="${escapeHtml(path)}" aria-expanded="${filesOpen}" aria-controls="${escapeHtml(filesPanelId(path))}" aria-label="${filesOpen ? 'Скрыть файлы' : 'Показать файлы'} в папке «${escapeHtml(name)}»">${icon('eye')}</button>`
    : '';
  const children = expanded ? cloudNodeChildren(path, depth) : '';
  const panel = !folder.all && filesOpen ? filesPanelMarkup(path) : '';
  const confirm = folder.confirmPath === path ? folderConfirmMarkup(path, name) : '';
  const title = displayCloudPath(path);
  return `<li class="folder-node" style="--depth:${depth}"${hiddenByFilter ? ' hidden' : ''}>
    <div class="folder-node-row${checked ? ' is-selected' : ''}">
      <label class="folder-node-main${disabled ? ' is-disabled' : ''}" data-row-path="${escapeHtml(path)}">
        <input class="folder-check" type="checkbox" data-path="${escapeHtml(path)}"${checked ? ' checked' : ''}${disabled ? ' disabled aria-disabled="true"' : ''} aria-label="${escapeHtml(folderAriaLabel(path, name, { covered }))}"${describedBy ? ` aria-describedby="${escapeHtml(describedBy)}"` : ''}>
        <span class="folder-check-mark" aria-hidden="true"></span>
        <span class="folder-icon" aria-hidden="true">${icon('folder')}</span>
        <span class="folder-row-text">
          <span class="folder-row-title">
            <span class="folder-row-name" title="${escapeHtml(title)}">${escapeHtml(name)}</span>
            ${tag}
          </span>
        </span>
      </label>
      <div class="folder-row-actions">${filesButton}${expandButton}</div>
    </div>
    ${confirm}
    ${panel}
    ${children}
  </li>`;
}

function cloudNodeChildren(path, depth) {
  const node = folder.nodes.get(path);
  const innerDepth = depth + 1;
  const wrap = (inner) => `<ul class="folder-children" id="${escapeHtml(childrenId(path))}">${inner}</ul>`;
  if (!node || node.loading) {
    return wrap(`<li class="folder-node-state" style="--depth:${innerDepth}">${skeletonMarkup(2)}<span>Загружаем папки…</span></li>`);
  }
  if (node.error) {
    return wrap(`<li class="folder-node-state" style="--depth:${innerDepth}"><span>${escapeHtml(friendlyError(node.error))}</span><button class="btn btn--ghost btn--sm" type="button" data-retry-node="${escapeHtml(path)}">Повторить</button></li>`);
  }
  if (!node.dirs.length) {
    return wrap(`<li class="folder-node-state" style="--depth:${innerDepth}">В этой папке нет подпапок</li>`);
  }
  return wrap(node.dirs.map((entry) => cloudNodeMarkup(entry.path, innerDepth)).join(''));
}

function renderSourceBar() {
  if (folder.context !== 'flow-source') return;
  const filterRow = $('#folder-show-existing-row');
  if (filterRow) filterRow.hidden = existingUnavailable;
  const toggle = $('#folder-show-existing');
  if (toggle) toggle.checked = !!folder.showExisting;
  const all = $('#select-disk');
  all.checked = folder.all;
  $('#disk-mode-label').textContent = folder.all && folder.excluded.length ? 'Весь диск с исключениями' : 'Весь диск';
  const unavailable = $('#folder-existing-note');
  if (unavailable) {
    unavailable.hidden = !existingUnavailable;
    unavailable.textContent = existingUnavailable ? 'Проверка недоступна на этом сервере' : '';
  }
  const errorBox = $('#folder-existing-error');
  const errorText = $('#folder-existing-error-text');
  const retry = $('#folder-existing-retry');
  const errorVisible = !!folder.existingError && !existingUnavailable;
  if (errorBox) errorBox.hidden = !errorVisible;
  if (errorText) {
    errorText.textContent = errorVisible ? 'Не удалось проверить, что уже скачано.' : '';
    errorText.title = errorVisible ? folder.existingError : '';
  }
  if (retry) retry.disabled = !errorVisible || folder.existingPending.size > 0;
}

function sourceFocusSelector() {
  const active = document.activeElement;
  if (!active || !active.matches) return '';
  if (active.matches('.folder-check')) return `.folder-check[data-path="${cssEscape(active.dataset.path || '')}"]`;
  if (active.matches('.folder-expand')) return `.folder-expand[data-expand="${cssEscape(active.dataset.expand || '')}"]`;
  if (active.matches('.folder-files-toggle')) return `.folder-files-toggle[data-preview="${cssEscape(active.dataset.preview || '')}"]`;
  if (active.matches('.file-check')) return `.file-check[data-file="${cssEscape(active.dataset.file || '')}"]`;
  if (active.matches('[data-files-close]')) return `[data-files-close="${cssEscape(active.dataset.filesClose || '')}"]`;
  if (active.matches('[data-files-retry]')) return `[data-files-retry="${cssEscape(active.dataset.filesRetry || '')}"]`;
  if (active.matches('[data-select-all]')) return `[data-select-all="${cssEscape(active.dataset.selectAll || '')}"]`;
  if (active.matches('[data-select-folder]')) return `[data-select-folder="${cssEscape(active.dataset.selectFolder || '')}"]`;
  if (active.matches('[data-confirm-folder]')) return `[data-confirm-folder="${cssEscape(active.dataset.confirmFolder || '')}"]`;
  if (active.matches('[data-confirm-cancel]')) return `[data-confirm-cancel="${cssEscape(active.dataset.confirmCancel || '')}"]`;
  if (active.matches('[data-retry-node]')) return `[data-retry-node="${cssEscape(active.dataset.retryNode || '')}"]`;
  if (active.matches('[data-folder-retry]')) return '[data-folder-retry]';
  return '';
}

function focusedTreePath() {
  const active = document.activeElement;
  if (!active || !active.closest) return '';
  const row = active.closest('[data-row-path]');
  return row ? String(row.dataset.rowPath || '') : '';
}

function renderSourceTree() {
  const tree = $('#flow-source-tree');
  if (!tree) return;
  const focusSelector = sourceFocusSelector();
  const scroll = tree.scrollTop;
  folder.keepVisiblePath = focusedTreePath() || folder.confirmPath || '';
  const root = folder.nodes.get('');
  if (!root || root.loading) {
    tree.innerHTML = loadingState('Загружаем папки…', 4);
  } else if (root.error) {
    const notFound = root.error.status === 404;
    const detail = notFound
      ? 'Похоже, облако отключено. Проверьте подключение и повторите.'
      : serverMessage(root.error);
    tree.innerHTML = folderErrorState('Не удалось загрузить папки', detail, 'data-folder-retry');
  } else {
    let html = `<ul class="folder-tree">${root.dirs.map((entry) => cloudNodeMarkup(entry.path, 0)).join('')}</ul>`;
    const files = folder.files.get('');
    if (files?.status === 'loaded' && files.files.length) {
      html += `<ul class="file-list root-files" aria-label="Файлы в корне диска">${files.files.map(file => fileMarkup('', file)).join('')}</ul>`;
      if (files.truncated) html += `<p class="folder-truncated">Показаны первые ${files.files.length} файлов. Остальные можно скачать вместе с диском.</p>`;
    } else if (files?.status === 'error') {
      html += folderErrorState('Не удалось загрузить файлы', serverMessage(files.error), 'data-files-retry=""');
    } else if (files?.status === 'loading') {
      html += '<p class="files-note" role="status">Загружаем файлы…</p>';
    } else if (!root.dirs.length) {
      html += `<p class="files-note">${files ? 'Диск пуст' : 'В корне нет папок'}</p>`;
    }
    const truncated = Array.from(folder.nodes.values()).some((node) => node && node.truncated);
    if (truncated) html += `<p class="folder-truncated">Показаны первые ${pluralFolders(500)}</p>`;
    tree.innerHTML = html;
    for (const checkbox of tree.querySelectorAll('.folder-check')) {
      checkbox.indeterminate = folderIsIndeterminate(checkbox.dataset.path || '');
    }
    for (const selectAll of tree.querySelectorAll('[data-select-all]')) {
      const path = selectAll.dataset.selectAll || '';
      const entry = folder.files.get(path);
      if (!entry || entry.status !== 'loaded') { selectAll.disabled = true; continue; }
      const visible = entry.files.map((file) => cloudApiPath(`${path}/${file.name}`));
      const chosen = visible.filter((file) => folder.selectedFiles.includes(file)).length;
      const fullyCovered = folder.all || folderNodeChecked(path);
      selectAll.checked = fullyCovered || (visible.length > 0 && chosen === visible.length);
      selectAll.indeterminate = !fullyCovered && chosen > 0 && chosen < visible.length;
      selectAll.disabled = fullyCovered || !visible.length;
    }
  }
  renderSourceBar();
  folder.keepVisiblePath = '';
  tree.scrollTop = scroll;
  if (folder.confirmFocus && folder.confirmPath) {
    const confirm = tree.querySelector(`[data-confirm-folder="${cssEscape(folder.confirmPath)}"]`);
    folder.confirmFocus = false;
    if (confirm) { confirm.focus({ preventScroll: true }); return; }
  }
  restoreFocus(tree, focusSelector);
}

/* --- выбор папок и файлов -------------------------------------------------- */

function clearSelectionAlert() {
  if (!folder.alert) return;
  folder.alert = '';
}

/* Лимиты считаем на нормализованном итоге: вложенные потомки входят в
   выбранный корень и не занимают отдельные места. */
function normalizedFolders(paths) {
  const roots = [];
  for (const path of Array.from(new Set(paths)).sort()) {
    if (!roots.some((root) => path === root || path.startsWith(`${root}/`))) roots.push(path);
  }
  return roots;
}

function normalizedFiles(folders, files) {
  const result = [];
  for (const file of Array.from(new Set(files)).sort()) {
    if (folders.some((root) => file.startsWith(`${root}/`))) continue;
    result.push(file);
  }
  return result;
}

function applySelection(folders, files) {
  const roots = normalizedFolders(folders);
  const loose = normalizedFiles(roots, files);
  if (roots.length > MAX_SOURCE_FOLDERS) {
    setFlowAlert('Можно выбрать не больше 20 папок');
    return false;
  }
  if (loose.length > MAX_SOURCE_FILES) {
    setFlowAlert('Можно выбрать не больше 100 отдельных файлов');
    return false;
  }
  folder.selected = roots;
  folder.selectedFiles = loose;
  return true;
}

function requestFolderConfirm(path) {
  if (!path || folder.all) return;
  const tree = $('#flow-source-tree');
  if (tree) folder.treeScroll = tree.scrollTop;
  folder.confirmPath = path;
  folder.confirmFocus = true;
  renderSourceTree();
}

function cancelFolderConfirm(path, restoreFocus = true) {
  folder.confirmPath = '';
  folder.confirmFocus = false;
  renderSourceTree();
  if (!restoreFocus) return;
  const checkbox = document.querySelector(`.folder-check[data-path="${cssEscape(path)}"]`);
  if (checkbox) checkbox.focus({ preventScroll: true });
}

function confirmFolderSelection(path) {
  if (!path || folder.all) return;
  folder.confirmPath = '';
  folder.confirmFocus = false;
  const ok = applySelection([...folder.selected, path], folder.selectedFiles);
  if (ok) clearSelectionAlert();
  renderSourceTree();
  renderFlowFooter();
  const checkbox = document.querySelector(`.folder-check[data-path="${cssEscape(path)}"]`);
  if (checkbox) checkbox.focus({ preventScroll: true });
  if (ok) flowAnnounce('Выбрана вся папка «{name}»', { name: displayPath(shortPath(path) || path) });
}

function toggleFolderSelection(path, checked) {
  if (!path) return;
  if (folder.all) {
    const excluded = folder.excluded.filter(root => root !== path && !root.startsWith(path + '/'));
    if (!checked) excluded.push(path);
    if (excluded.length > MAX_SOURCE_FOLDERS) {
      setFlowAlert('Можно исключить до 20 папок');
    } else {
      folder.excluded = excluded;
      folder.alert = '';
    }
    renderFlow();
    return;
  }
  folder.confirmPath = '';
  folder.confirmFocus = false;
  if (checked) {
    if (folderCovered(path)) {
      renderSourceTree();
      return;
    }
    if (!applySelection([...folder.selected, path], folder.selectedFiles)) {
      renderSourceTree();
      return;
    }
  } else {
    folder.selected = folder.selected.filter((selected) => selected !== path);
  }
  clearSelectionAlert();
  renderSourceTree();
  renderFlowFooter();
}

function toggleFileSelection(path, checked) {
  if (!path || folder.all) return;
  folder.confirmPath = '';
  if (checked) {
    if (folderCovered(path) || folder.selectedFiles.includes(path)) {
      renderSourceTree();
      return;
    }
    if (!applySelection(folder.selected, [...folder.selectedFiles, path])) {
      renderSourceTree();
      return;
    }
  } else {
    folder.selectedFiles = folder.selectedFiles.filter((file) => file !== path);
  }
  clearSelectionAlert();
  renderSourceTree();
  renderFlowFooter();
}

function toggleAllFiles(path, checked) {
  const entry = folder.files.get(path);
  if (!entry || entry.status !== 'loaded') return;
  if (folder.all || folderNodeChecked(path)) return;
  const visible = entry.files.map((file) => cloudApiPath(`${path}/${file.name}`));
  if (checked) {
    const rest = folder.selectedFiles.filter((file) => !visible.includes(file));
    const room = Math.max(0, MAX_SOURCE_FILES - rest.length);
    const missing = visible.filter((file) => !rest.includes(file));
    const added = missing.slice(0, room);
    applySelection(folder.selected, [...rest, ...added]);
    if (added.length < missing.length) setFlowAlert('Можно выбрать не больше 100 отдельных файлов');
    else clearSelectionAlert();
  } else {
    folder.selectedFiles = folder.selectedFiles.filter((file) => !visible.includes(file));
    clearSelectionAlert();
  }
  renderSourceTree();
  renderFlowFooter();
}

function toggleCloudNode(path) {
  if (!path) return;
  const tree = $('#flow-source-tree');
  if (tree) folder.treeScroll = tree.scrollTop;
  if (folder.expanded.has(path)) {
    folder.expanded.delete(path);
    renderSourceTree();
    return;
  }
  folder.expanded.add(path);
  const node = folder.nodes.get(path);
  if (!node || !node.loaded || node.error) loadCloudNode(path);
  else renderSourceTree();
}

async function loadCloudNode(path) {
  const token = folderToken;
  const previous = folder.nodes.get(path) || {};
  folder.nodes.set(path, { ...previous, loading: true, loaded: false, error: null });
  renderFlow();
  const account = currentAccount();
  try {
    if (!account) throw Object.assign(new Error('Подключение не найдено.'), { status: 404 });
    const data = await api(`/api/accounts/${encodeURIComponent(account.id)}/folders?path=${encodeURIComponent(path)}`, {
      timeout: API_TIMEOUT.folders,
    });
    if (token !== folderToken) return;
    const dirs = normalizeCloudDirs(data.dirs || data.entries, path);
    folder.nodes.set(path, {
      loading: false,
      loaded: true,
      error: null,
      dirs,
      truncated: !!data.truncated,
    });
    renderFlow();
    requestExisting(dirs.map((entry) => entry.path));
  } catch (error) {
    if (token !== folderToken) return;
    folder.nodes.set(path, { loading: false, loaded: false, error, dirs: [], truncated: false });
    renderFlow();
  }
}

/* --- панель файлов (инлайн под строкой папки) ------------------------------ */

function formatFileDate(value) {
  if (!value) return '';
  const date = new Date(value);
  if (Number.isNaN(date.getTime())) return '';
  const day = String(date.getDate()).padStart(2, '0');
  const month = String(date.getMonth() + 1).padStart(2, '0');
  const year = String(date.getFullYear()).slice(-2);
  return `${day}.${month}.${year}`;
}

function previewFileSize(value) {
  const size = Number(value);
  if (!Number.isFinite(size) || size < 0) return '';
  return humanBytes(size);
}

function fileMarkup(path, file) {
  const filePath = cloudApiPath(`${path}/${file.name}`);
  const covered = folder.all || folderNodeChecked(path);
  const selected = folder.selectedFiles.includes(filePath);
  const disabled = covered;
  const checked = covered || selected;
  const size = previewFileSize(file.size);
  const date = formatFileDate(file.modified);
  const label = `Скачать файл «${file.name}»${size ? `, ${size}` : ''}`;
  return `<li class="file-row">
    <label class="file-main${disabled ? ' is-disabled' : ''}">
      <input class="file-check" type="checkbox" data-file="${escapeHtml(filePath)}"${checked ? ' checked' : ''}${disabled ? ' disabled aria-disabled="true"' : ''} aria-label="${escapeHtml(label)}">
      <span class="folder-check-mark" aria-hidden="true"></span>
      <span class="file-name" title="${escapeHtml(file.name)}">${escapeHtml(displayPath(file.name))}</span>
      <span class="file-size">${escapeHtml(size)}</span>
      <span class="file-date">${escapeHtml(date)}</span>
    </label>
  </li>`;
}

function filesPanelMarkup(path) {
  const entry = folder.files.get(path);
  const name = displayPath(shortPath(path) || path);
  const covered = folder.all || folderNodeChecked(path);
  const label = `Файлы в «${name}»`;
  const focusSelector = sourceFocusSelector();
  const children = [];
  if (!entry || entry.status === 'loading') {
    children.push(`<div class="files-state" role="status" aria-busy="true">${skeletonMarkup(3)}<p>Загружаем файлы…</p></div>`);
  } else if (entry.status === 'error') {
    children.push(`<div class="files-state files-state--error">
      <p>${escapeHtml(serverMessage(entry.error))}</p>
      <button class="btn btn--secondary btn--sm" type="button" data-files-retry="${escapeHtml(path)}">Повторить</button>
    </div>`);
  } else if (!entry.files.length) {
    children.push('<div class="files-state"><p>В папке нет файлов</p></div>');
  } else {
    if (covered) {
      children.push('<p class="files-note">Папка выбрана целиком — все файлы скачаются.</p>');
    }
    children.push(`<label class="file-select-all" for="files-all-${escapeHtml(encodeURIComponent(path))}">
      <input id="files-all-${escapeHtml(encodeURIComponent(path))}" class="file-check" type="checkbox" data-select-all="${escapeHtml(path)}"${covered ? ' checked disabled aria-disabled="true"' : ''}>
      <span class="folder-check-mark" aria-hidden="true"></span>
      <span>Выбрать все файлы</span>
    </label>`);
    children.push(`<ul class="file-list">${entry.files.map((file) => fileMarkup(path, file)).join('')}</ul>`);
    if (entry.truncated) {
      const shown = Math.max(entry.files.length, Number(entry.limit) || CLOUD_FILES_LIMIT);
      children.push(`<p class="files-note">Показаны первые ${shown} файлов. Чтобы скачать всё, выберите папку.</p>`);
      if (!covered) {
        children.push(`<button class="btn btn--quiet btn--sm files-choose" type="button" data-select-folder="${escapeHtml(path)}">Выбрать папку</button>`);
      }
    }
  }
  return `<div class="files-panel" id="${escapeHtml(filesPanelId(path))}" role="group" aria-label="${escapeHtml(label)}">
    <div class="files-head">
      <p class="files-title" title="${escapeHtml(label)}">${escapeHtml(label)}</p>
      <button class="btn btn--ghost btn--sm files-hide" type="button" data-files-close="${escapeHtml(path)}">К папкам</button>
    </div>
    ${children.join('')}
  </div>`;
}

function normalizeCloudFiles(data) {
  const files = [];
  for (const raw of Array.isArray(data && data.files) ? data.files : []) {
    if (!raw) continue;
    /* Имя не обрезаем: хвостовой пробел — часть пути на Диске, иначе
       выберется и скачается другой файл. Отбрасываем только пустое имя. */
    const name = raw.name == null ? '' : String(raw.name);
    if (!name) continue;
    files.push({ name, size: raw.size, modified: raw.modified || '' });
  }
  return files;
}

function cancelCloudFiles() {
  if (!folder || !folder.filesInflight) return;
  for (const controller of folder.filesInflight.values()) {
    try { controller.abort(); } catch { /* запрос уже завершён */ }
  }
  folder.filesInflight.clear();
}

async function requestCloudFiles(path) {
  if (!cloudFilesAvailable()) return;
  const account = currentAccount();
  const entry = folder.files.get(path);
  if (!account || !entry) return;
  const token = folderToken;
  const limit = Number(entry.limit) || CLOUD_FILES_LIMIT;
  const controller = typeof AbortController === 'function' ? new AbortController() : null;
  if (controller) folder.filesInflight.set(path, controller);
  const isCurrent = () => token === folderToken
    && folder.files.get(path) === entry
    && (!controller || folder.filesInflight.get(path) === controller);
  entry.status = 'loading';
  entry.error = null;
  if (folder.filePanelPath === path) renderSourceTree();
  try {
    const data = await api(
      `/api/accounts/${encodeURIComponent(account.id)}/files?path=${encodeURIComponent(cloudApiPath(path))}&limit=${limit}`,
      { timeout: API_TIMEOUT.folders, signal: controller ? controller.signal : undefined },
    );
    if (!isCurrent()) return;
    entry.files = normalizeCloudFiles(data);
    const count = Number(data && data.count);
    entry.count = Number.isFinite(count) && count > 0 ? count : entry.files.length;
    entry.truncated = !!(data && data.truncated);
    entry.error = null;
    entry.status = 'loaded';
  } catch (error) {
    if (!isCurrent()) return;
    if (error && (error.status === 404 || error.status === 405)) {
      cloudFilesUnavailable = true;
      cancelCloudFiles();
      folder.files.clear();
      folder.filePanelPath = '';
      renderSourceTree();
      return;
    }
    entry.files = [];
    entry.truncated = false;
    entry.count = 0;
    entry.error = error;
    entry.status = 'error';
  } finally {
    if (controller && folder.filesInflight.get(path) === controller) folder.filesInflight.delete(path);
    if (token === folderToken && (!path || folder.filePanelPath === path)) renderSourceTree();
  }
}

function openFilePanel(path) {
  if (!path || !cloudFilesAvailable()) return;
  if (folder.filePanelPath === path) {
    closeFilePanel();
    return;
  }
  folder.filePanelPath = path;
  let entry = folder.files.get(path);
  renderSourceTree();
  if (!entry) {
    entry = {
      path,
      status: 'loading',
      files: [],
      count: 0,
      truncated: false,
      limit: CLOUD_FILES_LIMIT,
      error: null,
    };
    folder.files.set(path, entry);
    renderSourceTree();
    requestCloudFiles(path);
  }
}

function closeFilePanel() {
  const path = folder.filePanelPath;
  if (!path) return;
  folder.filePanelPath = '';
  renderSourceTree();
  const toggle = document.querySelector(`.folder-files-toggle[data-preview="${cssEscape(path)}"]`);
  if (toggle) toggle.focus({ preventScroll: true });
  else focusFolderContent();
}

function retryFilePanel(path) {
  const entry = folder.files.get(path);
  if (!entry || entry.status === 'loading') return;
  entry.status = 'loading';
  entry.error = null;
  entry.limit = CLOUD_FILES_LIMIT;
  renderSourceTree();
  requestCloudFiles(path);
}

/* --- что уже скачано в назначение ----------------------------------------- */

function existingScopeKey() {
  const account = currentAccount();
  return account ? `${account.id}\u0000${flowDest}` : '';
}

function syncExistingCache() {
  const scope = existingScopeKey();
  if (scope !== existingCacheScope) {
    existingCache.clear();
    existingCacheScope = scope;
  }
  return scope;
}

function resetExistingCache() {
  existingCache.clear();
  existingCacheScope = '';
  if (!folder) return;
  if (folder.existingPending) folder.existingPending.clear();
  if (folder.existingFailed) folder.existingFailed.clear();
  folder.existingError = '';
  folder.existingDest = '';
}

function existingKey(dest, path) {
  return `${dest}\u0000${path}`;
}

function existingEntry(path) {
  if (existingUnavailable || !flowDest || !path) return null;
  if (!syncExistingCache()) return null;
  return existingCache.get(existingKey(flowDest, path)) || null;
}

function existingIsDownloaded(entry) {
  return !!entry && entry.exists && entry.entries > 0;
}

function syncExistingDestination() {
  if (folder.existingDest === flowDest) return;
  folder.existingDest = flowDest;
  folder.existingPending.clear();
  folder.existingFailed.clear();
  folder.existingError = '';
  requestExistingForLoadedLevels();
}

async function requestExisting(paths, { retry = false } = {}) {
  if (existingUnavailable || folder.context !== 'flow-source' || !flowDest) return;
  const account = currentAccount();
  const dest = flowDest;
  if (!account || !dest) return;
  if (!syncExistingCache()) return;
  const unique = Array.from(new Set((Array.isArray(paths) ? paths : [])
    .map((path) => cloudApiPath(path))
    .filter(Boolean)));
  const pending = unique.filter((path) => (
    !folder.existingPending.has(path)
    && !existingCache.has(existingKey(dest, path))
    && (retry || !folder.existingFailed.has(path))
  ));
  if (!pending.length) return;
  if (retry) folder.existingError = '';
  const token = folderToken;
  for (const path of pending) folder.existingPending.add(path);
  const chunks = [];
  for (let index = 0; index < pending.length; index += EXISTING_BATCH) {
    chunks.push(pending.slice(index, index + EXISTING_BATCH));
  }
  try {
    for (let index = 0; index < chunks.length; index += 1) {
      const chunk = chunks[index];
      try {
        const data = await api('/api/jobs/existing', {
          method: 'POST',
          timeout: API_TIMEOUT.folders,
          body: JSON.stringify({ accountId: account.id, destPath: dest, sourcePaths: chunk }),
        });
        if (token !== folderToken) return;
        const items = Array.isArray(data && data.items) ? data.items : [];
        for (const item of items) {
          if (!item || !item.path) continue;
          const path = cloudApiPath(item.path);
          if (!path) continue;
          existingCache.set(existingKey(dest, path), {
            exists: !!item.exists,
            entries: Math.max(0, Number(item.entries) || 0),
          });
          folder.existingFailed.delete(path);
        }
        const answered = new Set(items.map((item) => cloudApiPath(item && item.path)).filter(Boolean));
        for (const path of chunk) {
          if (!answered.has(path)) folder.existingFailed.add(path);
        }
      } catch (error) {
        if (token !== folderToken) return;
        if (error && (error.status === 404 || error.status === 405)) {
          existingUnavailable = true;
          existingCache.clear();
          folder.showExisting = false;
          flowShowExisting = false;
          folder.existingFailed.clear();
          folder.existingError = '';
          if (!existingNoticeShown) {
            existingNoticeShown = true;
            showToast({
              type: 'info', id: 'existing-unavailable',
              title: 'Проверка недоступна на этом сервере',
              message: 'Можно выбирать любые папки.',
            });
          }
          if (folder.context === 'flow-source') {
            renderSourceBar();
            renderSourceTree();
            renderFlowFooter();
          }
          return;
        }
        for (const rest of chunks.slice(index)) {
          for (const path of rest) folder.existingFailed.add(path);
        }
        folder.existingError = serverMessage(error);
        break;
      }
    }
  } finally {
    for (const path of pending) folder.existingPending.delete(path);
    if (token === folderToken && folder.context === 'flow-source') {
      if (!folder.existingFailed.size) folder.existingError = '';
      renderSourceBar();
      renderSourceTree();
      renderFlowFooter();
    }
  }
}

function retryExisting() {
  if (existingUnavailable || !folder.existingFailed.size) return;
  requestExisting(Array.from(folder.existingFailed), { retry: true });
}

function requestExistingForLoadedLevels() {
  if (existingUnavailable || folder.context !== 'flow-source') return;
  for (const node of folder.nodes.values()) {
    if (!node || !node.loaded || !Array.isArray(node.dirs) || !node.dirs.length) continue;
    requestExisting(node.dirs.map((entry) => entry.path));
  }
}

/* --- переходы между шагами ------------------------------------------------ */

function syncSelectionFromFolder() {
  const account = currentAccount();
  excludedFolders = folder.all ? folder.excluded.slice().sort() : [];
  flowSourceAll = !!folder.all;
  flowShowExisting = !!folder.showExisting;
  cloudSelection = folder.all ? [] : folder.selected.slice().sort();
  cloudFileSelection = folder.all ? [] : folder.selectedFiles.slice().sort();
  cloudSelectionAccount = account ? account.id : '';
}

/* Шаг 1 → 2: фиксируем назначение, переносим сохранённый выбор в сессию.
   При входе из проверки тот же шаг возвращает к сводке с «Сохранить папку». */
function flowConfirmDestination() {
  if (folder.loading || folder.error || !folder.path || folder.writable === false) return;
  if (folder.resumeID) { resumeInFolder(); return; }
  flowDest = displayPath(folder.path);
  if (flowEditing === 'dest') {
    flowEditing = '';
    resetExistingCache();
    showFlowStep('flow-review');
    return;
  }

  folder.excluded = excludedFolders.slice();
  folder.all = !!flowSourceAll;
  folder.showExisting = !!flowShowExisting;
  folder.selected = cloudSelection.slice();
  folder.selectedFiles = cloudFileSelection.slice();
  folder.alert = '';
  showFlowStep('flow-source');
}

/* Шаг 2 → 1: выбор и раскрытые ветки остаются в сессии диалога. */
/* «Назад» из режима «Изменить» — отмена правки: сводка остаётся прежней,
   а незавершённый черновик не подменяет подтверждённые значения. */
function cancelFlowEdit() {
  if (flowEditing === 'source') {
    folder.selected = cloudSelection.slice();
    folder.selectedFiles = cloudFileSelection.slice();
    folder.alert = '';
  } else if (flowEditing === 'dest') {
    folder.path = flowDest || initialDestinationPath();
    folder.parent = null;
    folder.entries = [];
    folder.loaded = false;
    folder.error = null;
  }
  flowEditing = '';
  showFlowStep('flow-review');
}

function flowBackToDest() {
  if (folder.context !== 'flow-source') return;
  const tree = $('#flow-source-tree');
  if (tree) folder.treeScroll = tree.scrollTop;
  syncSelectionFromFolder();
  folder.alert = '';

  showFlowStep('flow-dest');
}

/* Шаг 2 → 3: подтверждаем источник и запускаем проверку. */
function flowToReview() {
  if (folderBusy()) return;
  const account = currentAccount();
  if (!account) return;
  if (!folder.all && !folder.selected.length && !folder.selectedFiles.length) {
    setFlowAlert('Выберите папки или файлы.');
    const first = document.querySelector('#flow-source-tree .folder-check:not([disabled])');
    if (first) first.focus({ preventScroll: true });
    return;
  }
  syncSelectionFromFolder();
  folder.alert = '';
  clearReviewError();
  flowEditing = '';

  showFlowStep('flow-review');
}

/* --- шаг 3: проверка ------------------------------------------------------- */

function flowPreflightKey() {
  const account = currentAccount();
  return [
    account ? account.id : '',
    flowSourceAll ? 'all' : 'selected',
    JSON.stringify(excludedFolders),
    cloudSelection.slice().sort().join('\n'),
    cloudFileSelection.slice().sort().join('\n'),
    displayPath(flowDest),
    'copy',
  ].join('\u0001');
}

function preflightTimeout(error) {
  if (!error) return false;
  if (error.kind === 'timeout') return true;
  const status = Number(error.status) || 0;
  return status === 408 || status === 504;
}

function cancelPreflight() {
  clearTimeout(reviewWaitTimer);
  reviewWaitTimer = 0;
  if (flowPreflight && flowPreflight.controller) {
    try { flowPreflight.controller.abort(); } catch { /* запрос уже завершён */ }
    flowPreflight.controller = null;
    if (flowPreflight.status === 'loading') flowPreflight.status = 'idle';
  }
}

/* Автоматическая оценка при входе на шаг 3. Повторный вызов того же ключа не
   создаёт второй запрос; поздние ответы отбрасываются по seq/ключу. Смена
   выбора отменяет ожидание старого ответа и запускает новый расчёт. */
function ensurePreflight({ retry = false, recheck = false } = {}) {
  if (folder.context !== 'flow-review') return;
  const account = currentAccount();
  if (!account) return;
  const key = flowPreflightKey();
  if (flowPreflight.key !== key) {
    cancelPreflight();
    flowPreflight = { key, status: 'idle', data: null, error: null, seq: 0, controller: null, startedAt: 0 };
  }
  if (flowPreflight.status === 'loading') return;
  if (!retry && !recheck && flowPreflight.status === 'ready') return;
  clearReviewError();
  if (flowPreflight.controller) cancelPreflight();
  const seq = flowPreflight.seq + 1;
  const controller = typeof AbortController === 'function' ? new AbortController() : null;
  const startedAt = Date.now();
  clearTimeout(reviewWaitTimer);
  flowPreflight = {
    key,
    status: 'loading',
    data: retry ? null : flowPreflight.data,
    error: null,
    seq,
    controller,
    startedAt,
  };
  reviewWaitTimer = setTimeout(() => {
    if (folder.context === 'flow-review' && flowPreflight.status === 'loading') renderReview();
  }, Math.max(0, ESTIMATE_SLOW_MS - (Date.now() - startedAt)) + 60);
  renderReview();
  renderFlowFooter();
  const payload = {
    accountId: account.id,
    ...selectedSourcePayload(),
    destPath: displayPath(flowDest),
  };
  (async () => {
    let data = null;
    let failure = null;
    try {
      data = await api('/api/preflight', {
        method: 'POST',
        timeout: API_TIMEOUT.preflight,
        signal: controller ? controller.signal : undefined,
        body: JSON.stringify(payload),
      });
    } catch (error) {
      failure = error;
    }
    if (seq !== flowPreflight.seq || flowPreflight.key !== key) return;
    if (controller && controller.signal.aborted) return;
    if (failure && failure.kind === 'aborted') return;
    clearTimeout(reviewWaitTimer);
    reviewWaitTimer = 0;
    flowPreflight = {
      key,
      status: failure ? 'error' : 'ready',
      data: failure ? null : (data || {}),
      error: failure,
      seq,
      controller: null,
      startedAt,
    };
    if (!failure) clearReviewError();
    if (folder.context === 'flow-review' && !folder.finished) {
      renderReview();
      renderFlowFooter();
      const view = estimateView();
      if (view.kind === 'error') {
        flowAnnounce(preflightTimeout(failure)
          ? 'Оценка не завершилась за 10 минут'
          : 'Не удалось оценить объём');
      } else if (view.kind === 'nofit') {
        flowAnnounce('Не хватает {size}', { size: translateText(humanBytes(estimateShortage(view))) });
      } else {
        flowAnnounce('Объём: {files} · {size}', { files: translateText(formatFiles(view.files)), size: translateText(humanBytes(view.bytes)) });
      }
    }
  })();
}

/* Одно место, где решается, что показать в строках «К скачиванию». */
function estimateView() {
  const cached = flowPreflight;
  if (cached.status === 'idle' || cached.status === 'loading') {
    return {
      kind: 'loading',
      slow: cached.status === 'loading' && cached.startedAt > 0
        && Date.now() - cached.startedAt >= ESTIMATE_SLOW_MS,
      files: 0,
      bytes: 0,
      free: 0,
    };
  }
  if (cached.status === 'error') {
    return { kind: 'error', timeout: preflightTimeout(cached.error), files: 0, bytes: 0, free: 0 };
  }
  const data = cached.data || {};
  const files = Math.max(0, Number(data.files) || 0);
  const bytes = Math.max(0, Number(data.bytes) || 0);
  const free = Math.max(0, Number(data.free) || 0);
  return { kind: data.fits === false ? 'nofit' : 'ready', files, bytes, free, partialEstimate: !!data.partialEstimate, destNonEmpty: !!data.destNonEmpty };
}

function estimateShortage(view) {
  /* Сервер блокирует перенос при 90% свободного места (transferLimit). */
  const usable = view.free - Math.floor(view.free / 10);
  return Math.max(0, (Number(view.bytes) || 0) - usable);
}

function estimateValueMarkup() {
  const view = estimateView();
  if (view.kind === 'loading') {
    let html = '<span class="review-value review-value--muted review-value--total" id="review-estimate" tabindex="-1">Считаем объём…</span>';
    if (view.slow) html += '<span class="review-sub">Оценка ещё идёт</span>';
    return html;
  }
  if (view.kind === 'error') {
    const title = view.timeout ? 'Оценка не завершилась за 10 минут' : 'Не удалось оценить объём';
    return `<span class="review-value review-value--muted review-value--total" id="review-estimate" tabindex="-1">${escapeHtml(title)}</span>
      <button class="btn btn--quiet btn--sm review-retry" type="button" id="review-retry">Повторить</button>`;
  }
  let html = `<span class="review-value review-value--total" id="review-estimate" tabindex="-1">${escapeHtml(formatFiles(view.files))} · ${escapeHtml(humanBytes(view.bytes))}</span>`;
  if (view.kind === 'nofit') {
    html += `<span class="review-short">${icon('warning', 'review-short-icon')}Не хватает ${escapeHtml(humanBytes(estimateShortage(view)))}</span>`;
  }
  if (view.partialEstimate) html += `<span class="review-sub">Свободно ${escapeHtml(humanBytes(view.free))}. Часть файлов уже может быть в этой папке.</span>`;
  if (view.files === 0 && view.bytes === 0) {
    html += '<span class="review-sub">Файлов не найдено — возможно, выбранные папки пусты.</span>';
  }
  return html;
}

/* Чипы источника: до 3 папок и до 3 файлов, остальные — «+N». */
function reviewChips(folders, files) {
  const shownFolders = reviewShowAll ? folders : folders.slice(0, 3);
  const shownFiles = reviewShowAll ? files : files.slice(0, 3);
  const hiddenCount = (folders.length - shownFolders.length) + (files.length - shownFiles.length);
  const chips = [
    ...shownFolders.map((path) => `<li class="review-chip" title="${escapeHtml(displayCloudPath(path))}">${escapeHtml(displayCloudPath(path))}</li>`),
    ...shownFiles.map((path) => `<li class="review-chip review-chip--file" title="${escapeHtml(displayPath(path))}">${icon('file')}<span>${escapeHtml(shortPath(path))}</span></li>`),
  ];
  let more = '';
  if (folders.length > 3 || files.length > 3) {
    more = `<li class="review-chip-more"><button class="btn btn--quiet btn--sm" type="button" id="review-show-all" aria-expanded="${reviewShowAll}">${reviewShowAll ? 'Свернуть' : `+${hiddenCount}`}</button></li>`;
  }
  return `<ul class="review-chips">${chips.join('')}${more}</ul>`;
}

function captureReviewFocus(scope) {
  const active = document.activeElement;
  if (!active || !scope.contains(active)) return '';
  if (active.id === 'review-retry') return '#review-retry';
  if (active.id === 'review-show-all') return '#review-show-all';
  if (active.id === 'review-estimate') return '#review-estimate';
  return '';
}

function destinationInUse(path) {
  const base = String(path || '').replace(/\/+$/, '');
  if (!base) return false;
  return state.jobs.some(job => {
    if (!ACTIVE_STATUSES.includes(job.status)) return false;
    const active = String(job.dest || '').replace(/\/+$/, '');
    return active && (base === active || base.startsWith(active + '/') || active.startsWith(base + '/'));
  });
}

/* Ошибка проверки не блокирует запуск: безопаснее предупредить, что папку
   могло не получиться проверить, чем скрыть это. */
function reviewFolderNotice(view) {
  if (view.kind === 'error') {
    return `<div class="review-notice" role="status">
      <strong>Не удалось проверить папку сохранения.</strong>
      Возможно, в ней уже есть файлы. Существующие файлы не будут перезаписаны — скачивание можно запустить.
    </div>`;
  }
  if (view.destNonEmpty) {
    return `<div class="review-notice" role="status">
      <strong>Папка уже содержит файлы.</strong>
      Существующие файлы не будут перезаписаны. Для чистой копии выберите другую папку или перенесите старые файлы.
    </div>`;
  }
  return '';
}

function renderReview() {
  const body = $('#review-body');
  if (!body || folder.context !== 'flow-review') return;
  const focusSelector = captureReviewFocus(body);
  const folders = flowSourceAll ? [] : cloudSelection;
  const files = flowSourceAll ? [] : cloudFileSelection;
  const sourceValue = flowSourceAll ? wholeDiskLabel(excludedFolders) : selectionLabel(folders, files);
  const view = estimateView();
  body.innerHTML = `
    <dl class="review-list">
      <div class="review-row">
        <dt>Источник</dt>
        <dd>
          <div class="review-line">
            <span class="review-value review-value--source">${escapeHtml(sourceValue)}</span>
            <button class="review-change" type="button" data-edit="source">Изменить</button>
          </div>
          ${folders.length || files.length ? reviewChips(folders, files) : ''}
        </dd>
      </div>
      <div class="review-row">
        <dt>Сохранить в</dt>
        <dd>
          <div class="review-line">
            <span class="review-path" title="${escapeHtml(flowDest)}">${escapeHtml(flowDest)}</span>
            <button class="review-change" type="button" data-edit="dest">Изменить</button>
          </div>
          ${destinationInUse(flowDest) ? '<span class="review-short">Здесь уже идёт загрузка. Выберите другую папку.</span>' : ''}
        </dd>
      </div>
      <div class="review-row">
        <dt>Объём выбора</dt>
        <dd class="review-estimate">${estimateValueMarkup()}</dd>
      </div>
    </dl>
    ${reviewFolderNotice(view)}`;
  let target = focusSelector ? body.querySelector(focusSelector) : null;
  if (!target && focusSelector === '#review-retry') target = body.querySelector('#review-estimate');
  if (target && !target.disabled) target.focus({ preventScroll: true });
}

function clearReviewError() {
  const node = $('#review-error');
  if (!node) return;
  node.hidden = true;
  node.textContent = '';
}

function reviewError(message) {
  const node = $('#review-error');
  if (!node) return;
  node.textContent = message || '';
  node.hidden = !message;
  if (message) node.focus({ preventScroll: true });
}

/* Потеря ответа: две повторные отправки того же ключа с нарастающей паузой. */
const START_RETRY_ATTEMPTS = 2;
const START_RETRY_DELAY = 800;

async function startTransfer() {
  if (flowBusy) return;
  const account = currentAccount();
  const dialog = $('#folder-dialog');
  if (!account) {
    requestCloseFlow();
    return;
  }
  clearReviewError();
  if (account.status === 'needs-auth') {
    reviewError('Доступ к облаку истёк. Войдите заново и повторите скачивание.');
    return;
  }
  if (!flowDest) {
    reviewError('Выберите папку на сервере и вернитесь к проверке.');
    return;
  }
  if (estimateView().kind === 'nofit') {
    reviewError('Свободного места не хватает. Измените папку или выбор.');
    return;
  }
  const primary = $('#folder-choose');
  const back = $('#folder-back');
  const estimate = estimateView();
  const facts = estimate.kind === 'ready' || estimate.kind === 'nofit'
    ? ` · ${formatFiles(estimate.files)} · ${humanBytes(estimate.bytes)}`
    : '';
  const selection = selectedSourcePayload();
  const {sourcePaths, sourceFiles} = selection;
  const destPath = flowDest;
  /* Тот же выбор — тот же ключ: повтор после потери ответа не создаст вторую
     задачу. Смена выбора или успешный старт дают новый ключ. */
  const token = launchToken(flowPreflightKey());
  const controller = typeof AbortController === 'function' ? new AbortController() : null;
  /* Поколение запуска: закрытие окна или новый вход создают другую сессию
     диалога. Ответ старого запроса не должен закрывать новый диалог. */
  const session = folder;
  const launchStale = () => folder !== session || !dialog || !dialog.open;
  flowLaunchAbort = controller;
  flowBusy = true;
  folder.status = 'Запускаем…';
  renderFlowFooter();
  flowAnnounce('Запускаем скачивание');
  if (primary) {
    setBusy(primary, true);
    primary.setAttribute('aria-label', 'Запускаем скачивание');
  }
  if (back) back.setAttribute('aria-disabled', 'true');
  if (dialog) dialog.setAttribute('aria-busy', 'true');
  let result = null;
  let failure = null;
  try {
    result = await createJob(account, selection, destPath, token, controller ? controller.signal : undefined);
  } catch (error) {
    failure = error;
  }
  /* Закрытие окна отменяет ожидание запуска. Сервер мог уже принять задачу:
     она появится в списке после следующего обновления. */
  if (failure && failure.kind === 'aborted') {
    if (!launchStale()) releaseStart();
    return;
  }
  if (launchStale()) return;
  if (!failure) {
    finishTransfer(dialog, sourcePaths, sourceFiles, destPath, facts, replayedAnswer(result));
    return;
  }
  if (idempotencyConflict(failure)) {
    resetLaunchToken();
    releaseStart();
    reviewError('Параметры изменились — проверьте выбор и запустите снова');
    return;
  }
  if (!startOutcomeUnknown(failure)) {
    releaseStart();
    reviewError(friendlyError(failure));
    return;
  }
  /* Ответ потерян. Повторяем тот же запрос с тем же ключом: сервер либо
     создаст задачу, либо вернёт уже созданную (200 replay), но не вторую. */
  folder.status = 'Проверяем, началось ли скачивание…';
  renderFlowFooter();
  flowAnnounce('Проверяем, началось ли скачивание');
  for (let attempt = 0; attempt < START_RETRY_ATTEMPTS; attempt += 1) {
    await new Promise((resolve) => setTimeout(resolve, START_RETRY_DELAY * (attempt + 1)));
    if (launchStale()) return;
    try {
      result = await createJob(account, selection, destPath, token, controller ? controller.signal : undefined);
    } catch (error) {
      failure = error;
      if (failure && failure.kind === 'aborted') {
        if (!launchStale()) releaseStart();
        return;
      }
      if (launchStale()) return;
      if (idempotencyConflict(error)) {
        resetLaunchToken();
        releaseStart();
        reviewError('Параметры изменились — проверьте выбор и запустите снова');
        return;
      }
      if (!startOutcomeUnknown(error)) {
        releaseStart();
        reviewError(friendlyError(error));
        return;
      }
      continue;
    }
    if (launchStale()) return;
    finishTransfer(dialog, sourcePaths, sourceFiles, destPath, facts, replayedAnswer(result));
    return;
  }
  if (launchStale()) return;
  releaseStart();
  reviewError('Не удалось подтвердить запуск. Проверьте «Сейчас»: возможно, задача уже началась.');
}

/* Ключ на попытку запуска: неизменный выбор переиспользует ключ, другой —
   получает новый. */
function launchToken(key) {
  if (!flowLaunchToken || flowLaunchKey !== key) {
    flowLaunchToken = newLaunchToken();
    flowLaunchKey = key;
  }
  return flowLaunchToken;
}

/* randomUUID есть не во всех браузерах; фолбэк остаётся в алфавите ключа
   [A-Za-z0-9._:-] и длине 8–128 символов. */
function newLaunchToken() {
  try {
    if (typeof crypto !== 'undefined' && typeof crypto.randomUUID === 'function') {
      return crypto.randomUUID();
    }
  } catch { /* старый браузер — ниже */ }
  try {
    const bytes = new Uint8Array(16);
    crypto.getRandomValues(bytes);
    return Array.from(bytes, (byte) => byte.toString(16).padStart(2, '0')).join('');
  } catch {
    return `${Date.now().toString(36)}${Math.random().toString(36).slice(2, 12)}`;
  }
}

function resetLaunchToken() {
  flowLaunchToken = '';
  flowLaunchKey = '';
}

/* Объём из проверки уходит вместе с запросом: сервер сохранит его в задаче и
   ограничит перенос этим размером. Устаревшая или незавершённая проверка
   ничего не отправляет. */
function launchExpectedBytes() {
  if (!flowPreflight || flowPreflight.key !== flowPreflightKey() || flowPreflight.status !== 'ready') return 0;
  const bytes = Math.max(0, Number(flowPreflight.data && flowPreflight.data.bytes) || 0);
  return bytes > 0 ? Math.round(bytes) : 0;
}

/* POST /api/jobs с ключом. meta отличает 201 (создано) от 200 (повтор). */
async function createJob(account, selection, destPath, token, signal) {
  return api('/api/jobs', {
    method: 'POST',
    signal,
    timeout: API_TIMEOUT.mutate,
    meta: true,
    body: JSON.stringify({
      accountId: account.id,
      /* Ключ считается по отсортированному выбору, поэтому тело тоже
         каноническое: смена порядка папок не даст 409 на тот же набор. */
      ...selection,
      destPath,
      /* Интерфейс всегда только добавляет и обновляет файлы: mode=copy. */
      mode: 'copy',
      expectedBytes: launchExpectedBytes(),
      clientToken: token,
    }),
  });
}

function replayedAnswer(result) {
  if (!result) return false;
  if ((Number(result.status) || 0) === 200) return true;
  return !!(result.headers && result.headers.get && result.headers.get('Idempotent-Replay') === 'true');
}

function idempotencyConflict(error) {
  if (!error || (Number(error.status) || 0) !== 409) return false;
  return String((error.data && error.data.code) || '') === 'idempotency_conflict';
}

/* Таймаут или обрыв сети: задача могла создаться, а ответ — нет. */
function startOutcomeUnknown(error) {
  if (!error) return false;
  return error.kind === 'timeout' || error.kind === 'network' || (Number(error.status) || 0) === 0;
}

function releaseStart() {
  const primary = $('#folder-choose');
  const back = $('#folder-back');
  const dialog = $('#folder-dialog');
  flowBusy = false;
  flowLaunchAbort = null;
  folder.status = '';
  if (primary) {
    setBusy(primary, false);
    primary.removeAttribute('aria-label');
  }
  if (back) back.removeAttribute('aria-disabled');
  if (dialog) {
    dialog.removeAttribute('aria-busy');
    setDialogCancelBlocked(dialog, false);
  }
  renderReview();
  renderFlowFooter();
}

function finishTransfer(dialog, sourcePaths, sourceFiles, destPath, facts, replayed) {
  flowFocusNow = true;
  resetFlowDraft();
  if (dialog && dialog.open) dialog.close();
  showToast({
    type: 'ok',
    title: replayed ? 'Скачивание уже запущено' : 'Скачивание началось',
    message: `${selectionLabel(sourcePaths, sourceFiles)} → ${displayPath(destPath)}${facts}`,
  });
  refreshAfterAction().catch(() => {}).then(() => {
    const next = $('#job-list .task-head button') || visibleStartButton();
    next?.focus({ preventScroll: true });
  });
}

/* --- закрытие ------------------------------------------------------------- */

function abortFlowLaunch() {
  if (flowLaunchAbort) {
    try { flowLaunchAbort.abort(); } catch { /* уже завершён */ }
    flowLaunchAbort = null;
  }
}

function requestCloseFlow() {
  const dialog = $('#folder-dialog');
  if (!dialog || !dialog.open) return;
  abortFlowLaunch();
  /* Закрытие X/Esc не очищает черновик: выбор шага 2 сохраняем в модуле. */
  if (folder.context === 'flow-source') {
    const tree = $('#flow-source-tree');
    if (tree) folder.treeScroll = tree.scrollTop;
    syncSelectionFromFolder();
  }
  forceCloseFolderDialog();
}

function forceCloseFolderDialog() {
  const dialog = $('#folder-dialog');
  if (!dialog) return;
  /* Смена hash и смена аккаунта закрывают окно так же, как X: ожидание
     запуска больше никому не нужно. */
  abortFlowLaunch();
  if (dialog.open) dialog.close();
  finishFolderDialog();
}

function finishFolderDialog() {
  const dialog = $('#folder-dialog');
  if (dialog && dialog.open) return;
  resumeAfterDialog();
  if (!folder || folder.finished) return;
  folder.finished = true;
  flowBusy = false;
  flowLaunchAbort = null;
  const primary = $('#folder-choose');
  if (primary) {
    setBusy(primary, false);
    primary.removeAttribute('aria-label');
  }
  /* Окно могли закрыть посреди запуска: снимаем busy-следы, иначе «Назад»
     остаётся aria-disabled с pointer-events:none в следующей сессии. */
  const back = $('#folder-back');
  if (back) {
    back.removeAttribute('aria-disabled');
    back.disabled = false;
  }
  if (dialog) {
    dialog.removeAttribute('aria-busy');
    setDialogCancelBlocked(dialog, false);
  }
  cancelPreflight();
  const opener = folder.opener;
  cancelCloudFiles();
  folderToken += 1;
  /* Черновик флоу остаётся в памяти; сбрасываем только сессию диалога. */
  folder = folderSession('flow-dest', null);
  if (flowFocusNow) {
    flowFocusNow = false;
    return;
  }
  const targetFocus = opener && opener.isConnected && opener.getClientRects().length ? opener : visibleStartButton();
  if (targetFocus && targetFocus.isConnected && targetFocus.getClientRects().length) focusSoon(targetFocus);
}

/* --- общий обработчик кнопок футера --------------------------------------- */

function flowChooseAction() {
  if (flowBusy) return;
  if (folder.context === 'flow-dest') {
    flowConfirmDestination();
    return;
  }
  if (folder.context === 'flow-source') {
    flowToReview();
    return;
  }
  if (folder.context === 'flow-review') {
    startTransfer();
  }
}

function flowBackAction() {
  if (folder.context === 'flow-dest') {
    if (flowEditing === 'dest') {
      cancelFlowEdit();
      return;
    }
    requestCloseFlow();
    return;
  }
  if (folder.context === 'flow-source') {
    if (flowEditing === 'source') {
      cancelFlowEdit();
      return;
    }
    flowBackToDest();
    return;
  }
  if (folder.context === 'flow-review') {
    if (flowBusy) return;
    flowEditing = '';

    showFlowStep('flow-source');
  }
}

/* --- список файлов задания ------------------------------------------------ */

const JOB_FILES_PAGE = 100;
const JOB_FILES_REFRESH_MS = 5000;
const JOB_FILE_STATES = new Set(['done', 'active', 'pending']);
const JOB_FILE_STATE_META = {
  done: { mark: icon('check'), label: 'Загружен' },
  active: { mark: '<span class="job-file-spinner"></span>', label: 'Загружается' },
  pending: { mark: '<span class="job-file-dot"></span>', label: 'Ожидает' },
};

/* Состояние списка живёт в кэше по id: перерисовка карточки не теряет
   загруженные страницы, прокрутку и открытую панель. */
function jobFilesEntry(id) {
  let entry = jobFilesCache.get(id);
  if (!entry) {
    entry = {
      status: 'idle', /* idle | loading | ready | error */
      error: '',
      moreError: '',
      files: [],
      byPath: new Map(),
      pages: [],
      nextOffset: 0,
      total: null,
      hasMore: false,
      truncated: false,
      partial: false,
      open: false,
      loadingMore: false,
      refreshInFlight: false,
      refreshedDone: false,
      seq: 0,
      timer: null,
    };
    jobFilesCache.set(id, entry);
  }
  return entry;
}

function jobFilesLive(job) {
  return !!job && (job.status === 'queued' || job.status === 'running' || job.status === 'stopping');
}

/* Финальный refresh нужен любому терминальному статусу: последний опрос мог
   застать файл в active, а задача уже не изменится. */
function jobFilesTerminal(job) {
  return !!job && (job.status === 'done' || PAUSED_STATUSES.includes(job.status));
}

function jobFilesJob(id) {
  return state.jobs.find((job) => job.id === id) || null;
}

function jobFilesPanel(id) {
  const row = document.querySelector(`#job-list .job-row[data-id="${cssEscape(id)}"]`);
  return row ? row.querySelector('.job-files') : null;
}

function fetchJobFilesPage(id, offset, limit) {
  const query = `offset=${encodeURIComponent(offset)}&limit=${encodeURIComponent(limit)}`;
  return api(`/api/jobs/${encodeURIComponent(id)}/files?${query}`, { timeout: API_TIMEOUT.folders });
}

function normalizeJobFile(file) {
  const filePath = String((file && file.path) || '');
  if (!filePath) return null;
  return {
    path: filePath,
    size: Math.max(0, Number(file && file.size) || 0),
    state: file && JOB_FILE_STATES.has(file.state) ? file.state : 'done',
  };
}

function jobFilesPageMeta(data, offset, files) {
  const source = data || {};
  const totalValue = source.total !== undefined && source.total !== null ? Number(source.total) : NaN;
  const countValue = source.count !== undefined && source.count !== null ? Number(source.count) : NaN;
  const total = Number.isFinite(totalValue) ? totalValue : Number.isFinite(countValue) ? countValue : files.length;
  const pageOffset = Number.isFinite(Number(source.offset)) ? Number(source.offset) : offset;
  const hasMore = source.hasMore !== undefined && source.hasMore !== null
    ? !!source.hasMore
    : !source.truncated && pageOffset + files.length < total;
  return { total, offset: pageOffset, hasMore, truncated: !!source.truncated, partial: !!source.partial };
}

function mergeJobFilesPage(entry, data, offset, updateCursor) {
  const source = Array.isArray(data && data.files) ? data.files : [];
  const files = source.map(normalizeJobFile).filter(Boolean);
  for (const file of files) {
    const known = entry.byPath.get(file.path);
    if (known) {
      known.size = file.size;
      known.state = file.state;
    } else {
      entry.byPath.set(file.path, file);
      entry.files.push(file);
    }
  }
  const meta = jobFilesPageMeta(data, offset, files);
  if (updateCursor) {
    entry.total = meta.total;
    entry.hasMore = meta.hasMore;
    entry.truncated = meta.truncated;
    entry.partial = meta.partial;
    entry.nextOffset = meta.offset + files.length;
    if (!entry.pages.includes(meta.offset)) {
      entry.pages.push(meta.offset);
      entry.pages.sort((a, b) => a - b);
    }
  }
  return meta;
}

/* Refresh перечитывает ровно загруженные страницы и собирает список заново:
   файл, исчезнувший из источника, не должен остаться в панели, а total не
   может быть меньше показанного. Порядок страниц и файлов внутри страницы
   остаётся серверным, поэтому сортировка и offset-пагинация те же. */
function replaceJobFilesPages(entry, pages, results) {
  const files = [];
  const byPath = new Map();
  let lastMeta = null;
  let lastPageSize = 0;
  results.forEach((data, index) => {
    const pageFiles = (Array.isArray(data && data.files) ? data.files : [])
      .map(normalizeJobFile)
      .filter(Boolean);
    for (const file of pageFiles) {
      const known = byPath.get(file.path);
      if (known) {
        known.size = file.size;
        known.state = file.state;
      } else {
        byPath.set(file.path, file);
        files.push(file);
      }
    }
    lastMeta = jobFilesPageMeta(data, pages[index], pageFiles);
    lastPageSize = pageFiles.length;
  });
  entry.files = files;
  entry.byPath = byPath;
  if (lastMeta) {
    entry.total = Math.max(lastMeta.total, files.length);
    entry.hasMore = lastMeta.hasMore;
    entry.truncated = lastMeta.truncated;
    entry.partial = lastMeta.partial;
    entry.nextOffset = lastMeta.offset + lastPageSize;
  }
}

function renderJobFiles(panel, id) {
  if (!panel || !panel.isConnected) return;
  const entry = jobFilesCache.get(id);
  if (!entry) {
    panel.innerHTML = '';
    return;
  }
  if (entry.status === 'loading') {
    panel.innerHTML = '<p class="job-files-status" role="status">Читаем список файлов…</p>';
    return;
  }
  if (entry.status === 'error') {
    panel.innerHTML = `<p class="job-files-status job-files-status--error" role="status">${escapeHtml(entry.error || 'Не удалось прочитать список файлов.')}</p>
      <button class="btn btn--link" type="button" data-action="job-files-retry" data-id="${escapeHtml(id)}">Повторить</button>`;
    return;
  }
  const job = jobFilesJob(id);
  const partialNotice = 'Не удалось прочитать часть папок — список может быть неполным.';
  if (!entry.files.length) {
    const message = entry.partial
      ? partialNotice
      : jobFilesLive(job)
        ? 'Файлы ещё не появились. Список обновится автоматически.'
        : job && job.status === 'done'
          ? 'В папке загрузки файлов не найдено.'
          : 'Файлы ещё не появились.';
    panel.innerHTML = `<p class="job-files-status${entry.partial ? ' job-files-status--warning' : ''}" role="status">${message}</p>`;
    return;
  }
  /* Перерисовка после опроса не должна сбрасывать прокрутку и фокус. */
  const focused = panel.contains(document.activeElement) ? document.activeElement : null;
  const focusAction = focused && focused.dataset ? focused.dataset.action : '';
  const scrollTop = panel.scrollTop;
  const items = entry.files.map((file) => {
    const meta = JOB_FILE_STATE_META[file.state] || JOB_FILE_STATE_META.done;
    const activeText = file.state === 'active' ? '<span class="job-file-state-text">Загружается</span>' : '';
    /* Видимый текст «Загружается» уже озвучивается, для остальных
       состояний подпись добавляет скрытый текст. */
    const stateLabel = file.state === 'active' ? '' : `<span class="sr-only">${meta.label}</span>`;
    return `<li class="job-file" data-state="${file.state}" data-path="${escapeHtml(file.path)}">
      <span class="job-file-state" aria-hidden="true">${meta.mark}</span>
      <span class="job-file-path" title="${escapeHtml(displayPath(file.path))}">${escapeHtml(displayPath(file.path))}</span>
      <span class="job-file-size">${humanBytes(file.size)}</span>
      ${activeText}
      ${stateLabel}
    </li>`;
  }).join('');
  const total = Math.max(entry.files.length, Number.isFinite(entry.total) ? entry.total : 0);
  const summary = entry.hasMore || entry.files.length < total
    ? `Файлов: ${total} · показано ${entry.files.length}`
    : `Файлов: ${total}`;
  const moreLabel = entry.loadingMore ? 'Загружаем…' : entry.moreError ? 'Повторить' : 'Загрузить дальше';
  const moreState = entry.loadingMore ? ' aria-busy="true" aria-disabled="true"' : '';
  const more = entry.hasMore
    ? `<button class="btn btn--link job-files-more" type="button" data-action="job-files-more" data-id="${escapeHtml(id)}"${moreState}>${moreLabel}</button>`
    : '';
  const moreError = entry.moreError && entry.hasMore
    ? `<p class="job-files-status job-files-status--error" role="status">${escapeHtml(entry.moreError)}</p>`
    : '';
  const partial = entry.partial
    ? `<p class="job-files-status job-files-status--warning" role="status">${partialNotice}</p>`
    : '';
  const truncated = !entry.partial && entry.truncated
    ? '<p class="job-files-more">В папке слишком много файлов — показаны не все.</p>'
    : '';
  panel.innerHTML = `<p class="job-files-summary">${summary}</p><ul class="job-files-list">${items}</ul>${moreError}${more}${partial}${truncated}`;
  panel.scrollTop = scrollTop;
  if (focusAction) {
    const target = panel.querySelector(`[data-action="${cssEscape(focusAction)}"]`);
    if (target) target.focus({ preventScroll: true });
  }
}

function startJobFilesTimer(id) {
  const entry = jobFilesCache.get(id);
  if (!entry || entry.timer || !entry.open || entry.status !== 'ready') return;
  entry.timer = setInterval(() => { jobFilesTick(id); }, JOB_FILES_REFRESH_MS);
}

function stopJobFilesTimer(id) {
  const entry = jobFilesCache.get(id);
  if (!entry || !entry.timer) return;
  clearInterval(entry.timer);
  entry.timer = null;
}

function releaseJobFiles(id) {
  const entry = jobFilesCache.get(id);
  if (!entry) return;
  entry.open = false;
  stopJobFilesTimer(id);
}

function forgetJobFiles(id) {
  stopJobFilesTimer(id);
  jobFilesCache.delete(id);
}

/* Сервер вытесняет старые задачи из истории. Кэш панели такой задачи уже
   никто не откроет, поэтому удаляем его вместе с таймером. */
function pruneJobFilesCache(jobs) {
  if (!jobFilesCache.size) return;
  const present = new Set((jobs || []).map(job => job.id));
  for (const id of Array.from(jobFilesCache.keys())) {
    if (!present.has(id)) forgetJobFiles(id);
  }
}

async function jobFilesTick(id) {
  const entry = jobFilesCache.get(id);
  if (!entry || !entry.open) {
    stopJobFilesTimer(id);
    return;
  }
  /* Скрытая вкладка не опрашивает сервер: таймер не останавливаем, чтобы
     после возврата продолжился обычный интервал. */
  if (document.hidden) return;
  const job = jobFilesJob(id);
  if (!jobFilesLive(job)) {
    stopJobFilesTimer(id);
    if (jobFilesTerminal(job)) await finalRefreshJobFiles(id, entry);
    return;
  }
  entry.refreshedDone = false;
  await refreshLoadedJobFiles(id);
}

async function refreshLoadedJobFiles(id) {
  const entry = jobFilesCache.get(id);
  if (!entry || entry.refreshInFlight || !entry.open || entry.status !== 'ready' || !entry.pages.length) return false;
  entry.refreshInFlight = true;
  const seq = entry.seq;
  const pages = entry.pages.slice();
  const pageCount = entry.pages.length;
  try {
    const results = await Promise.all(pages.map((offset) => fetchJobFilesPage(id, offset, JOB_FILES_PAGE)));
    if (seq !== entry.seq || !entry.open) return false;
    if (entry.pages.length === pageCount) {
      replaceJobFilesPages(entry, pages, results);
    } else {
      /* Пока шёл опрос, догрузили следующую страницу: её данных нет в снимке,
         поэтому в этом тике сливаем страницы и не трогаем курсор. Следующий
         тик пересоберёт список целиком, когда набор страниц стабилизируется. */
      results.forEach((data, index) => {
        mergeJobFilesPage(entry, data, pages[index], false);
      });
    }
    const panel = jobFilesPanel(id);
    if (panel) renderJobFiles(panel, id);
    return true;
  } catch {
    /* Тихо: следующий тик или рендер повторит, уже показанный список не стираем. */
    return false;
  } finally {
    entry.refreshInFlight = false;
  }
}

/* Один финальный refresh на терминальный статус. Флаг снимаем только после
   успеха: иначе один сетевой сбой навсегда оставил бы active-спиннер. */
async function finalRefreshJobFiles(id, entry) {
  const current = entry || jobFilesCache.get(id);
  if (!current || current.refreshedDone || !current.open || current.status !== 'ready') return;
  if (!jobFilesTerminal(jobFilesJob(id))) return;
  current.refreshedDone = true;
  const refreshed = await refreshLoadedJobFiles(id);
  if (!refreshed && jobFilesCache.get(id) === current) current.refreshedDone = false;
}

/* Вызывается из renderJobList: сверяет открытую панель с текущим статусом. */
function syncJobFilesRow(job, row) {
  const toggle = row.querySelector('.job-files-toggle');
  const panel = row.querySelector('.job-files');
  if (!toggle || !panel) return;
  const entry = jobFilesCache.get(job.id);
  if (job.status === 'verifying') {
    if (toggle.getAttribute('aria-expanded') === 'true') {
      toggle.setAttribute('aria-expanded', 'false');
      toggle.innerHTML = `${icon('chevron', 'job-files-chevron')}Подробнее`;
    }
    panel.hidden = true;
    if (entry) entry.open = false;
    stopJobFilesTimer(job.id);
    return;
  }
  const expanded = toggle.getAttribute('aria-expanded') === 'true';
  if (!expanded) {
    panel.hidden = true;
    if (entry) entry.open = false;
    stopJobFilesTimer(job.id);
    return;
  }
  panel.hidden = false;
  if (entry) entry.open = true;
  if (jobFilesLive(job)) {
    if (entry) entry.refreshedDone = false;
    if (entry && entry.status === 'ready') startJobFilesTimer(job.id);
    return;
  }
  stopJobFilesTimer(job.id);
  /* Последний ответ опроса мог застать задачу ещё активной — обновляем
     загруженные страницы один раз после любого терминального статуса. */
  if (entry && entry.status === 'ready' && !entry.refreshedDone) {
    finalRefreshJobFiles(job.id, entry);
  }
}

function toggleJobFiles(id, trigger) {
  const row = trigger.closest('.job-row');
  const panel = row ? row.querySelector('.job-files') : null;
  if (!panel) return;
  const open = trigger.getAttribute('aria-expanded') === 'true';
  if (open) {
    trigger.setAttribute('aria-expanded', 'false');
    trigger.innerHTML = `${icon('chevron', 'job-files-chevron')}Подробнее`;
    panel.hidden = true;
    releaseJobFiles(id);
    return;
  }
  trigger.setAttribute('aria-expanded', 'true');
  trigger.innerHTML = `${icon('chevron', 'job-files-chevron')}Скрыть`;
  panel.hidden = false;
  const entry = jobFilesEntry(id);
  entry.open = true;
  const job = jobFilesJob(id);
  if (entry.status === 'ready') {
    renderJobFiles(panel, id);
    if (jobFilesLive(job)) {
      entry.refreshedDone = false;
      startJobFilesTimer(id);
      refreshLoadedJobFiles(id);
    } else {
      stopJobFilesTimer(id);
      /* Файлы завершённой, неудачной или приостановленной задачи больше не
         меняются, но статусы могли остаться «Загружается» с последнего
         опроса активной задачи. */
      if (jobFilesTerminal(job) && !entry.refreshedDone) finalRefreshJobFiles(id, entry);
    }
    return;
  }
  if (entry.status === 'loading') {
    renderJobFiles(panel, id);
    return;
  }
  if (entry.status === 'error') {
    renderJobFiles(panel, id);
    return;
  }
  loadJobFiles(id, panel);
}

async function loadJobFiles(id, panel) {
  const entry = jobFilesEntry(id);
  entry.seq += 1;
  const seq = entry.seq;
  entry.status = 'loading';
  entry.error = '';
  entry.moreError = '';
  entry.files = [];
  entry.byPath = new Map();
  entry.pages = [];
  entry.nextOffset = 0;
  entry.total = null;
  entry.hasMore = false;
  entry.truncated = false;
  entry.partial = false;
  entry.loadingMore = false;
  entry.refreshedDone = false;
  stopJobFilesTimer(id);
  renderJobFiles(panel, id);
  try {
    const data = await fetchJobFilesPage(id, 0, JOB_FILES_PAGE);
    if (seq !== entry.seq) return;
    mergeJobFilesPage(entry, data, 0, true);
    entry.status = 'ready';
  } catch (error) {
    if (seq !== entry.seq) return;
    entry.status = 'error';
    entry.error = friendlyError(error);
  }
  if (!entry.open) return;
  const target = jobFilesPanel(id) || panel;
  renderJobFiles(target, id);
  if (entry.status === 'ready' && jobFilesLive(jobFilesJob(id))) startJobFilesTimer(id);
}

async function loadMoreJobFiles(id, trigger) {
  const entry = jobFilesCache.get(id);
  if (!entry || entry.status !== 'ready' || !entry.hasMore || entry.loadingMore) return;
  entry.loadingMore = true;
  entry.moreError = '';
  const seq = entry.seq;
  const offset = entry.nextOffset;
  setBusy(trigger, true);
  try {
    const data = await fetchJobFilesPage(id, offset, JOB_FILES_PAGE);
    if (seq !== entry.seq) return;
    mergeJobFilesPage(entry, data, offset, true);
  } catch (error) {
    if (seq !== entry.seq) return;
    entry.moreError = friendlyError(error);
  } finally {
    entry.loadingMore = false;
    if (trigger.isConnected) setBusy(trigger, false);
    if (entry.open) {
      const panel = jobFilesPanel(id);
      if (panel) renderJobFiles(panel, id);
    }
  }
}

/* --- events --------------------------------------------------------------- */

$('#add-drive').addEventListener('click', () => { location.hash = '#/setup'; });
$('#home-view').addEventListener('change', event => {
  if (event.target.id !== 'drive-picker') return;
  activateAccount(event.target.value);
  render();
});
$('#home-view').addEventListener('click', async (event) => {
  const trigger = event.target.closest('button[data-action]');
  if (!trigger) return;
  /* aria-disabled не мешает повторному нажатию с клавиатуры — гасим здесь. */
  if (isBusyControl(trigger)) return;
  const action = trigger.dataset.action;
  const id = trigger.dataset.id || '';

  if (action === 'connect' || action === 'reconnect') {
    location.hash = '#/setup';
    return;
  }

  if (action === 'job-files') {
    toggleJobFiles(id, trigger);
    return;
  }
  if (action === 'job-files-retry') {
    const row = trigger.closest('.job-row');
    const panel = row ? row.querySelector('.job-files') : null;
    if (panel) loadJobFiles(id, panel);
    return;
  }
  if (action === 'job-files-more') {
    loadMoreJobFiles(id, trigger);
    return;
  }
  if (action === 'change-dest') {
    const job = accountJobs().find(item => item.id === id);
    if (job && PAUSED_STATUSES.includes(job.status) && job.mode !== 'sync') chooseResumeDestination(job, trigger);
    return;
  }

  if (action === 'dismiss-job') {
    const job = accountJobs().find(item => item.id === id);
    if (!job || job.status !== 'done') return;
    dismissedJobs.add(id);
    forgetJobFiles(id);
    resumedJobs.delete(id);
    jobPercentFloor.delete(id);
    try { localStorage.setItem('cloud-ferry.dismissed-jobs', JSON.stringify([...dismissedJobs])); }
    catch { /* Скрытие продолжает работать до перезагрузки страницы. */ }
    renderNow();
    return;
  }

  if (action === 'exit') {
    trigger.closest('details').open = false;
    openExitDialog();
    return;
  }

  if (action === 'start-flow') {
    openFlowStart(trigger);
    return;
  }

  if (action === 'account-open') {
    openAccountPanel();
    return;
  }

  try {
    if (action === 'copy-failures') { await copyFailures(id, trigger); return; }
    if (action === 'refresh') {
      setBusy(trigger, true);
      try {
        await loadData();
        render();
        announce('Данные обновлены');
      } catch (error) {
        showToast({
          type: 'error', title: 'Не удалось обновить данные', message: friendlyError(error),
          action: { label: 'Повторить', onClick: () => {
            const current = $('#cell-now [data-action="refresh"]');
            if (current) current.click();
          } },
        });
      } finally {
        if (trigger.isConnected) setBusy(trigger, false);
      }
      return;
    }
    if (action === 'stop') await stopJob(id, trigger);
    else if (action === 'resume') await resumeJob(id, trigger);
  } catch (error) {
    const retry = action === 'stop'
      ? () => stopJob(id, null)
      : () => resumeJob(id, null);
    showToast({
      type: 'error',
      title: action === 'stop'
        ? 'Не удалось приостановить скачивание'
        : 'Не удалось продолжить скачивание',
      message: friendlyError(error),
      action: { label: 'Повторить', onClick: retry },
    });
  }
});

/* Панель аккаунта: чип — единственный вход, Esc и «Закрыть» возвращают
   фокус на него. Выход из аккаунта живёт только в меню «•••» на главном,
   в панели — проверка доступа и места. */
document.addEventListener('click', (event) => {
  for (const menu of document.querySelectorAll('.drive-menu[open], .account-menu[open]')) {
    if (!menu.contains(event.target)) menu.open = false;
  }
});
document.addEventListener('keydown', (event) => {
  const menus = document.querySelectorAll('.drive-menu[open], .account-menu[open]');
  if (event.key === 'Escape' && menus.length) {
    for (const menu of menus) {
      menu.open = false;
      menu.querySelector('summary')?.focus();
    }
  }
});
$('#settings-button')?.addEventListener('click', () => openAccountPanel());
$('#account-switcher')?.addEventListener('click', (event) => {
  const action = event.target.closest ? event.target.closest('[data-account-action]') : null;
  if (!action) return;
  const menu = action.closest('details');
  if (menu) menu.open = false;
  if (action.dataset.accountAction === 'add') {
    location.hash = '#/setup';
    return;
  }
  const id = action.dataset.id || '';
  if (!id) return;
  if (action.dataset.accountAction === 'exit') {
    if (selectedAccountID !== id) { activateAccount(id); render(); }
    openExitDialog();
    return;
  }
  activateAccount(id);
  render();
});
$('#account-probe')?.addEventListener('click', () => probeAccount($('#account-probe')));
/* Проверка места в ячейке «Свободно на Umbrel»: probe обновляет занятое на
   Диске, loadData внутри него — свободное на сервере (/api/system). */
$('#account-server-probe')?.addEventListener('click', () => probeAccount($('#account-server-probe')));

$('#account-dialog')?.addEventListener('keydown', (event) => keepDialogFocus(event.currentTarget, event));
$('#account-dialog')?.addEventListener('close', () => { finishAccountDialog(); });
$('#account-dialog')?.addEventListener('cancel', (event) => {
  event.preventDefault();
  closeAccountPanel(true);
});

/* setup events */
$('#setup-body').addEventListener('keydown', (event) => {
  const option = event.target.closest ? event.target.closest('.method-option') : null;
  if (option) {
    /* Стрелки/Home/End двигают выбор внутри радиогруппы способов входа. */
    const options = $$('#setup-body .method-option');
    const index = options.indexOf(option);
    let next = -1;
    if (event.key === 'ArrowRight' || event.key === 'ArrowDown') next = (index + 1) % options.length;
    else if (event.key === 'ArrowLeft' || event.key === 'ArrowUp') next = (index - 1 + options.length) % options.length;
    else if (event.key === 'Home') next = 0;
    else if (event.key === 'End') next = options.length - 1;
    if (next >= 0) {
      event.preventDefault();
      chooseMethod(options[next].dataset.method);
    }
    return;
  }
  if (event.key !== 'Enter' || event.shiftKey) return;
  const target = event.target;
  if (!target || target.tagName !== 'INPUT' || target.disabled) return;
  event.preventDefault();
  if (wizard.method === 'yandex') {
    if (!yandexAuth.available) saveYandexSetup();
    else startYandexDevice();
  } else onSetupNext();
});
$('#setup-body').addEventListener('input', (event) => {
  clearFieldError(event.target);
  saveSetupFields();
  setupError('');
});
$('#setup-body').addEventListener('submit', (event) => {
  if (!event.target.closest('#setup-form')) return;
  event.preventDefault();
  runConnect();
});
$('#setup-body').addEventListener('click', (event) => {
  const method = event.target.closest('[data-method]');
  if (method) { chooseMethod(method.dataset.method); return; }
  if (event.target.closest('#yandex-start, #yandex-retry')) { startYandexDevice(); return; }
  if (event.target.closest('#yandex-setup-reset')) { resetYandexSetup(); return; }
  if (event.target.closest('#yandex-setup-save')) { saveYandexSetup(); return; }
  if (event.target.closest('#yandex-cancel')) { cancelYandexAttempt(); return; }
  if (event.target.closest('#copy-device-code')) {
    copyText(yandexAuth.userCode).then(() => setYandexLive('Код скопирован.'), () => setYandexLive('Выделите код и скопируйте вручную.'));
    return;
  }
  if (event.target.closest('#copy-client-scope')) {
    copyText('cloud_api:disk.read').then(
      () => setupStatus('Доступ скопирован.'),
      () => setupStatus('Скопируйте cloud_api:disk.read вручную.')
    );
    return;
  }
  if (event.target.closest('#f-pass-toggle')) { togglePassword(); }
});

$('#setup-next').addEventListener('click', onSetupNext);
$('#setup-back').addEventListener('click', onSetupBack);

/* Закрытие вкладки/уход со страницы: поток не должен висеть на сервере. */
window.addEventListener('pagehide', () => {
  stopYandexFlow({ cancel: true, keepalive: true });
});
/* Возврат из bfcache: поток уже отменён, поэтому показываем экран способа
   заново, а не устаревшую панель с кодом без таймеров. */
window.addEventListener('pageshow', (event) => {
  if (!event.persisted) return;
  if ($('#setup-view').hidden || wizard.method !== 'yandex') return;
  resetYandexState();
  renderSetup({ focusTitle: false });
  refreshYandexAvailability();
});

/* dialogs */
/* Chrome может не присылать close после Esc-закрытия, поэтому очистку и возврат
   фокуса выполняем явно для каждого пути закрытия; close — запасной. */
function focusSoon(element, allowOverride = null) {
  if (!element) return;
  let tries = 0;
  const apply = () => {
    if (!element.isConnected) return;
    const active = document.activeElement;
    /* Не отбираем фокус, если пользователь уже перешёл в другой контрол. */
    if (active && active !== element && active !== document.body && active !== allowOverride && tries > 0) return;
    element.focus({ preventScroll: true });
    if (document.activeElement !== element && tries < 12) { tries += 1; setTimeout(apply, 60); }
  };
  setTimeout(apply, 0);
}

/* После закрытия модального диалога отдаём накопленные уведомления и
   голосовые сообщения: до этого они были в inert-области. */
function resumeAfterDialog() {
  flushDeferredToasts();
  flushDeferredAnnouncements();
}

function finishExitDialog() {
  resumeAfterDialog();
  const target = [
    $('#settings-button'),
    document.querySelector('.account-pill.is-active .account-menu summary'),
    document.querySelector('.account-pill.is-active .account-select'),
    document.querySelector('.plus-tile'),
  ].find((element) => element && element.getClientRects().length > 0);
  if (target) focusSoon(target);
}

/* Модальный диалог сам удерживает фокус, но Chrome делает остановку на body
   при переходе через последний элемент — замыкаем Tab вручную. */
function keepDialogFocus(dialog, event) {
  if (event.key !== 'Tab') return;
  const focusables = Array.from(dialog.querySelectorAll('button:not([disabled]), a[href], input:not([disabled]), select, textarea, [tabindex]:not([tabindex="-1"])'))
    .filter((element) => element.getClientRects().length > 0 || element === document.activeElement);
  if (!focusables.length) return;
  const first = focusables[0];
  const last = focusables[focusables.length - 1];
  const active = document.activeElement;
  if (event.shiftKey && (active === first || !dialog.contains(active))) {
    event.preventDefault();
    last.focus({ preventScroll: true });
  } else if (!event.shiftKey && (active === last || !dialog.contains(active))) {
    event.preventDefault();
    first.focus({ preventScroll: true });
  }
}

/* Помечает кнопки закрытия диалога недоступными. Нужно только для DELETE
   аккаунта: запрос уже отправлен и отменять его нельзя. */
function setDialogCancelBlocked(dialog, blocked) {
  if (!dialog) return;
  for (const button of dialog.querySelectorAll('[data-dialog-close]')) {
    if (blocked) button.setAttribute('aria-disabled', 'true');
    else button.removeAttribute('aria-disabled');
  }
}

function closeDialog(dialog) {
  if (!dialog || !dialog.open) return false;
  if (dialog.id === 'exit-dialog' && exitBusy) return false;
  if (dialog.id === 'folder-dialog') {
    requestCloseFlow();
    return true;
  }
  dialog.close();
  if (dialog.id === 'exit-dialog') finishExitDialog();
  return true;
}

/* Смена hash закрывает открытые диалоги; черновик флоу при этом сохраняется. */
function closeDialogsForRoute() {
  for (const dialog of $$('dialog[open]')) {
    if (dialog.id === 'exit-dialog' && exitBusy) continue;
    if (dialog.id === 'folder-dialog') {
      forceCloseFolderDialog();
      continue;
    }
    closeDialog(dialog);
  }
}

for (const button of $$('[data-dialog-close]')) {
  button.addEventListener('click', () => {
    const dialog = button.closest('dialog');
    if (dialog && dialog.id === 'folder-dialog') {
      requestCloseFlow();
      return;
    }
    closeDialog(dialog);
  });
}

$('#exit-dialog')?.addEventListener('keydown', (event) => keepDialogFocus(event.currentTarget, event));
$('#exit-dialog')?.addEventListener('close', () => { finishExitDialog(); });
$('#exit-dialog')?.addEventListener('cancel', (event) => {
  event.preventDefault();
  if (exitBusy) return; // Esc не прерывает уже отправленный DELETE
  closeDialog(event.currentTarget);
});

/* --- события флоу «Новое скачивание» -------------------------------------- */

/* Esc: сначала закрывает открытую форму создания папки, затем диалог.
   Закрытие во время запуска разрешено: ожидание ответа отменяется, а сервер
   мог уже принять задачу. «Назад» на это время остаётся aria-disabled. */
function handleFlowEscape() {
  abortFlowLaunch();
  if (folder.confirmPath) {
    cancelFolderConfirm(folder.confirmPath);
    return;
  }
  if (folder.createOpen && folder.context !== 'flow-source') {
    closeFolderCreate();
    return;
  }
  requestCloseFlow();
}

$('#folder-dialog')?.addEventListener('keydown', (event) => {
  if (event.key === 'Escape') {
    event.preventDefault();
    event.stopPropagation();
    handleFlowEscape();
    return;
  }
  keepDialogFocus(event.currentTarget, event);
});
$('#folder-dialog')?.addEventListener('close', () => { finishFolderDialog(); });
$('#folder-dialog')?.addEventListener('cancel', (event) => {
  event.preventDefault();
  handleFlowEscape();
});

$('#folder-choose')?.addEventListener('click', flowChooseAction);
$('#folder-back')?.addEventListener('click', flowBackAction);

$('#folder-up')?.addEventListener('click', (event) => {
  if (event.currentTarget.getAttribute('aria-disabled') === 'true') return;
  navigateUp();
});

$('#folder-create')?.addEventListener('click', openFolderCreate);
$('#folder-create-cancel')?.addEventListener('click', () => closeFolderCreate());
$('#folder-create-panel')?.addEventListener('submit', (event) => {
  event.preventDefault();
  createFolder();
});
$('#folder-new-name')?.addEventListener('input', () => clearFolderCreateError());
$('#folder-new-name')?.addEventListener('keydown', (event) => {
  if (event.key === 'Enter') {
    event.preventDefault();
    event.stopPropagation();
    createFolder();
    return;
  }
  if (event.key === 'Escape') {
    event.preventDefault();
    event.stopPropagation();
    closeFolderCreate();
  }
});

/* Шаг 1: список папок на сервере и повтор загрузки. */
$('#flow-dest-body')?.addEventListener('click', (event) => {
  if (event.target.closest('[data-folder-retry]')) {
    loadFolder(folder.path || initialDestinationPath(), true);
    return;
  }
  const row = event.target.closest('[data-folder-path]');
  if (!row) return;
  folderNavigate(row.dataset.folderPath);
});

/* Шаг 2: клавиши/клики по дереву: eye, шеврон, повтор уровня, «Выбрать папку». */
$('#flow-source-tree')?.addEventListener('click', (event) => {
  const confirmYes = event.target.closest('[data-confirm-folder]');
  if (confirmYes) {
    confirmFolderSelection(confirmYes.dataset.confirmFolder || '');
    return;
  }
  const confirmNo = event.target.closest('[data-confirm-cancel]');
  if (confirmNo) {
    cancelFolderConfirm(confirmNo.dataset.confirmCancel || '');
    return;
  }
  /* Смешанная галка означает частичный выбор. Клик по ней не расширяет
     выбор молча — сначала компактное подтверждение на всю папку. Chrome
     меняет checked до события click, поэтому смотрим на модель выбора. */
  const checkbox = event.target.closest('.folder-check');
  if (checkbox && !checkbox.disabled) {
    const path = checkbox.dataset.path || '';
    if (!folder.all && !folderNodeChecked(path) && folderIsIndeterminate(path)) {
      event.preventDefault();
      checkbox.checked = false;
      requestFolderConfirm(path);
      return;
    }
  }
  const filesClose = event.target.closest('[data-files-close]');
  if (filesClose) {
    closeFilePanel();
    return;
  }
  const filesRetry = event.target.closest('[data-files-retry]');
  if (filesRetry) {
    retryFilePanel(filesRetry.dataset.filesRetry || '');
    return;
  }
  const selectFolder = event.target.closest('[data-select-folder]');
  if (selectFolder) {
    const path = selectFolder.dataset.selectFolder || '';
    toggleFolderSelection(path, true);
    return;
  }
  const filesToggle = event.target.closest('[data-preview]');
  if (filesToggle) {
    openFilePanel(filesToggle.dataset.preview || '');
    return;
  }
  if (event.target.closest('[data-folder-retry]')) {
    loadCloudNode('');
    return;
  }
  const retry = event.target.closest('[data-retry-node]');
  if (retry) {
    loadCloudNode(retry.dataset.retryNode || '');
    return;
  }
  const expand = event.target.closest('[data-expand]');
  if (expand) {
    toggleCloudNode(expand.dataset.expand || '');
  }
});

$('#flow-source-tree')?.addEventListener('change', (event) => {
  const target = event.target;
  if (target.matches('.folder-check')) {
    const path = target.dataset.path || '';
    /* Запоздавший change от клика по смешанной галке: выбор уже подтверждается
       отдельным действием, тихо расширять его нельзя. */
    if (folder.confirmPath === path && target.checked) {
      target.checked = false;
      return;
    }
    toggleFolderSelection(path, target.checked);
    return;
  }
  if (target.matches('.file-check') && target.dataset.selectAll) {
    toggleAllFiles(target.dataset.selectAll, target.checked);
    return;
  }
  if (target.matches('.file-check') && target.dataset.file) {
    toggleFileSelection(target.dataset.file, target.checked);
  }
});

$('#select-disk').addEventListener('change', event => {
  folder.all = event.target.checked;
  folder.excluded = [];
  folder.alert = '';
  folder.confirmPath = '';
  renderFlow();
  requestExistingForLoadedLevels();
});

/* «Показать уже скачанные» — только видимость. Выбор и payload не меняются:
   снятая галка прячет известные совпадения, но не трогает отметки. */
$('#folder-show-existing')?.addEventListener('change', (event) => {
  if (folder.context !== 'flow-source') return;
  folder.showExisting = !!event.target.checked;
  flowShowExisting = folder.showExisting;
  folder.confirmPath = '';
  renderSourceBar();
  renderSourceTree();
  renderFlowFooter();
  flowAnnounce(folder.showExisting ? 'Показаны уже скачанные' : 'Уже скачанные скрыты');
});

$('#folder-existing-retry')?.addEventListener('click', retryExisting);

/* Шаг 3: повтор оценки, «Изменить» у строк сводки, раскрытие выбора. */
$('#review-body')?.addEventListener('click', (event) => {
  if (event.target.closest('#review-retry')) {
    ensurePreflight({ retry: true });
    const anchor = $('#review-estimate');
    if (anchor) anchor.focus({ preventScroll: true });
    return;
  }
  if (event.target.closest('#review-show-all')) {
    reviewShowAll = !reviewShowAll;
    renderReview();
    const button = $('#review-show-all');
    if (button) button.focus({ preventScroll: true });
    return;
  }
  const edit = event.target.closest('[data-edit]');
  if (!edit) return;
  clearReviewError();
  if (edit.dataset.edit === 'source') {
    flowEditing = 'source';
    showFlowStep('flow-source');
    return;
  }
  flowEditing = 'dest';
  showFlowStep('flow-dest');
});

$('#exit-confirm')?.addEventListener('click', confirmExit);
for (const button of $$('.js-offline-retry')) {
  button.addEventListener('click', () => retryConnection(button));
}

window.addEventListener('hashchange', () => {
  route();
});

/* --- boot ----------------------------------------------------------------- */

(async function boot() {
  try {
    await loadData();
    hideBoot();
    route();
  } catch {
    /* Первый запрос не прошёл: скелет остаётся на месте, под шапкой
       появляется полоса «Нет связи» с повтором. */
    const bootView = $('#boot-view');
    if (bootView) bootView.setAttribute('aria-busy', 'false');
    setOffline(true);
  } finally {
    /* Даже если первый запрос не прошёл, опрос должен сам восстановить
       связь — иначе «Повторить» остаётся единственным путём. */
    startPolling();
  }
})();
