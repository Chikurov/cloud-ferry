'use strict';

/* English UI layer.
   Русский — язык по умолчанию и источник всех строк интерфейса. Английский
   включается в настройках, сохраняется в localStorage и переводит уже
   отрисованный DOM: статические подписи, динамические карточки, диалоги,
   тосты и серверные сообщения. Отдельный файл, потому что CSP запрещает
   inline-скрипты; DOM-слой выбран, чтобы не переписывать сотни шаблонов
   app.js и не менять поведение русского интерфейса. */
(function (global) {
  const STORAGE_KEY = 'cloudferry-lang';
  const DEFAULT_LANG = 'ru';
  const SUPPORTED = ['ru', 'en'];
  const CYRILLIC = /[\u0400-\u04FF]/;
  const SKIP_TAGS = new Set(['SCRIPT', 'STYLE', 'TEXTAREA']);
  const ATTRS = ['title', 'aria-label', 'placeholder', 'alt', 'aria-description', 'aria-valuetext'];
  /* Пользовательские данные (имена папок и файлов, логины, пути) не переводим
     ни в тексте, ни в title/aria. Явный data-i18n-skip — для новых шаблонов;
     селекторы закрывают уже отрисованные app.js/transfer-view.js узлы. */
  const SKIP_SELECTOR = [
    '[data-i18n-skip]',
    '#account-login',
    '#account-cell-login',
    '#folder-path',
    '.folder-row-name',
    '.file-name',
    '.review-path',
    '.review-chip',
    '.job-file-path',
    '.now-failure-list li',
    '#live',
    '#flow-live'
  ].join(', ');

  function readLang() {
    /* preview.html?lang=en — явный выбор языка для конкретной страницы.
       В обычном приложении параметра нет, и работает сохранённый выбор. */
    try {
      const forced = new URLSearchParams(location.search).get('lang');
      if (SUPPORTED.includes(forced)) return forced;
    } catch (e) { /* location может быть недоступен в тестовой среде */ }
    try {
      const saved = localStorage.getItem(STORAGE_KEY);
      if (SUPPORTED.includes(saved)) return saved;
    } catch (e) { /* хранилище браузера может быть недоступно */ }
    return DEFAULT_LANG;
  }

  let lang = readLang();

  /* A fresh browser has no localStorage entry. Use the language saved on the
     server (set by another browser or by the widget setup) as the fallback. */
  function syncLanguageFromServer() {
    let saved = null;
    try {
      if (new URLSearchParams(location.search).get('lang')) return;
      saved = localStorage.getItem(STORAGE_KEY);
    } catch (e) { return; }
    if (typeof fetch !== 'function') return;
    fetch('/api/state', {headers: {'Accept': 'application/json'}})
      .then((response) => response.ok ? response.json() : null)
      .then((state) => {
        if (!state || !SUPPORTED.includes(state.language)) return;
        if (saved) {
          /* This browser already has a choice; make the widget follow it. */
          if (saved !== state.language) rememberLanguage(saved);
          return;
        }
        if (state.language === lang) return;
        lang = state.language;
        setDocumentLang(lang);
        syncLangControls();
        try { localStorage.setItem(STORAGE_KEY, lang); } catch (e) { /* без сохранения */ }
        if (lang === 'en') start();
      })
      .catch(() => {});
  }

  function setDocumentLang(value) {
    document.documentElement.setAttribute('lang', value);
    document.documentElement.setAttribute('data-lang', value);
  }

  function syncLangControls() {
    for (const button of document.querySelectorAll('[data-lang-value]')) {
      button.setAttribute('aria-pressed', button.getAttribute('data-lang-value') === lang ? 'true' : 'false');
    }
  }

  /* ?lang= — разовый выбор для страницы. После явного переключения убираем
     его из URL, иначе сохранённый выбор снова перебьётся при перезагрузке. */
  function clearForcedLang() {
    try {
      const url = new URL(location.href);
      if (!url.searchParams.has('lang')) return;
      url.searchParams.delete('lang');
      history.replaceState(null, '', url);
    } catch (e) { /* history недоступна — ничего не ломаем */ }
  }

  /* Keep the server-side widget in sync with the browser choice. The reload
     happens immediately; keepalive lets this small POST finish during unload. */
  function rememberLanguage(value) {
    try {
      const request = fetch('/api/settings/language', {
        method: 'POST',
        headers: {'Content-Type': 'application/json'},
        body: JSON.stringify({language: value}),
        keepalive: true
      });
      if (request && typeof request.catch === 'function') request.catch(() => {});
    } catch (e) { /* статический preview или недоступный сервер */ }
  }

  function setLang(value) {
    const next = SUPPORTED.includes(value) ? value : DEFAULT_LANG;
    rememberLanguage(next);
    if (next === lang) {
      try { localStorage.setItem(STORAGE_KEY, next); } catch (e) { /* без сохранения */ }
      clearForcedLang();
      return;
    }
    try { localStorage.setItem(STORAGE_KEY, next); } catch (e) { /* без сохранения */ }
    lang = next;
    setDocumentLang(next);
    syncLangControls();
    clearForcedLang();
    /* Перезагрузка — самый простой способ гарантировать, что весь интерфейс,
       включая уже открытые диалоги и подсказки, показан на одном языке. */
    location.reload();
  }

  /* --- словарь ------------------------------------------------------------- */

  /* Ключ — точная русская строка из UI или сервера, значение — английская.
     Числа, даты, единицы и склонения обрабатываются правилами ниже, поэтому
     здесь только законченные тексты и короткие части смешанной разметки. */
  const PHRASES = {
    /* shell, boot, offline */
    'Для работы Cloud Ferry нужен JavaScript. Включите его в настройках браузера и обновите страницу.': 'Cloud Ferry requires JavaScript. Enable it in your browser settings and reload the page.',
    'Загрузка Cloud Ferry': 'Loading Cloud Ferry',
    'Загрузка данных': 'Loading data',
    'Нет связи с сервером': 'No connection to the server',
    'Проверьте, что приложение запущено': 'Check that the app is running',
    'Показаны последние данные': 'Showing the last known data',
    'Повторить': 'Retry',
    'Настройки': 'Settings',
    'Вход': 'Sign in',
    '1. Создайте приложение': '1. Create an application',
    'и укажите доступ': 'and grant access',
    '2. Скопируйте ID и секрет': '2. Copy the ID and secret',
    'Скопировать cloud_api:disk.read': 'Copy cloud_api:disk.read',
    'Скопировать доступ': 'Copy access',
    'Подключённые аккаунты': 'Connected accounts',
    'Меню аккаунта': 'Account menu',
    'Новая загрузка': 'New download',
    'Без @yandex.ru': 'Without @yandex.ru',
    'Нужна подписка Яндекс 360': 'Yandex 360 subscription required',
    'Создать пароль ↗': 'Create password ↗',
    'Переключить': 'Switch',
    'Отключить': 'Disconnect',
    'Подключить ещё аккаунт': 'Connect another account',
    'Вставьте ID приложения.': 'Enter the app ID.',
    'Вставьте секрет приложения.': 'Enter the app secret.',
    'Доступ скопирован.': 'Access copied.',
    'Подключить диск': 'Connect a disk',
    'Выйти из аккаунта?': 'Sign out of your account?',
    'Активное скачивание остановится.': 'Active downloads will stop.',
    'Остаться': 'Stay',
    'Выйти': 'Sign out',
    'Логин': 'Login',
    'Доступ': 'Access',
    'Проверить': 'Check',
    'Войти заново': 'Sign in again',
    'Занято на Яндекс Диске': 'Used on Yandex Disk',
    'Свободно на Umbrel': 'Free on Umbrel',
    'Тема': 'Theme',
    'Тема оформления': 'Theme',
    'Светлая': 'Light',
    'Тёмная': 'Dark',
    'Язык': 'Language',
    'Язык интерфейса': 'Interface language',
    'Русский': 'Russian',
    'Закрыть': 'Close',

    /* statuses and units (units also have rules) */
    'В очереди': 'Queued',
    'Идёт скачивание': 'Downloading',
    'Останавливаем…': 'Stopping…',
    'Проверяем файлы': 'Verifying files',
    'Готово': 'Done',
    'Завершено с пропусками': 'Completed with skips',
    'Не удалось': 'Failed',
    'Пауза': 'Paused',
    'Завершена': 'Completed',
    'Продолжаем…': 'Resuming…',
    'Начинается': 'Starting',
    'Проверяем, что уже скачано…': 'Checking what is already downloaded…',
    'Ожидает запуска': 'Waiting to start',
    'Проверяем целостность': 'Verifying files',
    'Считаем объём…': 'Calculating size…',
    'Загружен': 'Downloaded',
    'Загружается': 'Downloading',
    'Ожидает': 'Pending',
    'Список файлов недоступен.': 'File list unavailable.',

    /* generic errors */
    'Сервер не ответил. Попробуйте ещё раз.': 'The server did not respond. Try again.',
    'Сервер не отвечает. Проверьте связь и повторите.': 'The server is not responding. Check the connection and try again.',
    'Запрос отменён.': 'Request canceled.',
    'Нужно войти заново. Откройте подключение и повторите вход.': 'You need to sign in again. Open the connection and sign in again.',
    'Действие сейчас невозможно. Завершите текущую операцию и повторите.': 'This action is not possible right now. Finish the current operation and try again.',
    'Проверка файлов ещё идёт. Дождитесь её окончания и выйдите из аккаунта.': 'The file check is still running. Wait for it to finish, then sign out.',
    'Скачивание ещё останавливается. Подождите немного и повторите выход.': 'The download is still stopping. Wait a moment and try signing out again.',
    'Слишком много запросов, повторите позже.': 'Too many requests. Try again later.',
    'Сервис недоступен. Повторите позже.': 'The service is unavailable. Try again later.',
    'В папке назначения не хватает свободного места. Освободите место или выберите другую папку.': 'Not enough free space in the destination folder. Free up space or choose another folder.',
    'Не удалось определить свободное место в папке назначения. Попробуйте ещё раз.': 'Could not determine free space in the destination folder. Try again.',
    'Объём скачивания не может быть отрицательным.': 'The download size cannot be negative.',
    'Скачивание приостанавливается': 'Pausing the download',
    'Не найдено. Возможно, данные уже изменились.': 'Not found. The data may have changed.',
    'Не удалось выполнить запрос. Попробуйте ещё раз.': 'The request failed. Try again.',
    'Скрыть уведомление': 'Dismiss notification',
    'Связь с сервером восстановлена': 'Connection to the server restored',
    'Не удалось обновить данные': 'Could not refresh data',
    'Обновить': 'Refresh',
    'Данные обновлены': 'Data refreshed',
    'Попробуйте ещё раз.': 'Try again.',

    /* boot / home */
    'Скачать': 'Download',
    'Активный диск. Нажмите, чтобы переключить': 'Active disk. Click to switch',
    'Действия с диском': 'Disk actions',
    'Выйти из аккаунта': 'Sign out',
    'Загрузки': 'Downloads',
    'Доступ к диску истёк': 'Disk access expired',
    'Неизвестное состояние загрузки': 'Unknown download state',
    'Яндекс Диск': 'Yandex Disk',
    'Облако': 'Cloud',
    'Весь диск': 'Entire disk',
    'Идёт скачивание: {source}': 'Downloading: {source}',
    'Скачивание приостановлено. {source} · {destination}': 'Download paused. {source} · {destination}',
    'Выбрана вся папка «{name}»': 'The whole folder “{name}” is selected',
    'Не хватает {size}': 'Short by {size}',
    'Объём: {files} · {size}': 'Size: {files} · {size}',
    'Весь Диск': 'Entire disk',
    'Весь диск с исключениями': 'Entire disk with exclusions',
    'Нужно войти заново': 'Sign in again',

    /* setup / auth */
    'Вход в Cloud Ferry': 'Sign in to Cloud Ferry',
    'Выберите способ входа.': 'Choose a sign-in method.',
    'Яндекс ID (QR)': 'Yandex ID (QR)',
    'Логин и пароль': 'Login and password',
    'Способ входа': 'Sign-in method',
    'Логин без @yandex.ru': 'Login without @yandex.ru',
    'Например, ivan.petrov': 'For example, ivan.petrov',
    'Пароль приложения': 'App password',
    'Пароль из Яндекс ID': 'Yandex ID password',
    'Показать пароль': 'Show password',
    'Скрыть пароль': 'Hide password',
    'Вход по логину и паролю доступен только с активной подпиской Яндекс 360. QR-вход работает без подписки.': 'Signing in with a login and password requires an active Yandex 360 subscription. QR sign-in works without a subscription.',
    'Логин — без': 'Login — without',
    ', пароль — приложения.': ', app password.',
    'Создать пароль приложения ↗': 'Create an app password ↗',
    'QR-код создаётся автоматически. Отсканируйте его телефоном и подтвердите доступ; код действует 10 минут.': 'The QR code is generated automatically. Scan it with your phone and confirm access; the code is valid for 10 minutes.',
    'Войти через Яндекс': 'Sign in with Yandex',
    'Изменить настройки QR': 'Change QR settings',
    'QR-вход ещё не настроен. Это одноразовая настройка Cloud Ferry на этом сервере.': 'QR sign-in is not configured yet. This is a one-time Cloud Ferry setup on this server.',
    'Откройте': 'Open',
    'Выберите тип «Для авторизации пользователей» и доступ': 'Choose the “For user authorization” type and the',
    'Скопируйте из приложения ID и секрет.': 'Copy the ID and secret from the app.',
    'Сохранить и получить QR': 'Save and get QR',
    'QR-код для входа через Яндекс': 'QR code for signing in with Yandex',
    'Наведите камеру телефона на QR-код или откройте страницу Яндекса вручную.': 'Point your phone camera at the QR code or open the Yandex page manually.',
    'Код для входа': 'Sign-in code',
    'Скопировать код': 'Copy code',
    'Введите код без дефиса. Откройте': 'Enter the code without dashes. Open',
    'Код действует': 'Code is valid for',
    'Отменить': 'Cancel',
    'Можно выбрать другой способ входа.': 'You can choose another sign-in method.',
    'Получить новый код': 'Get a new code',
    'Получить код': 'Get code',
    'Код истёк': 'Code expired',
    'Ждём подтверждение…': 'Waiting for confirmation…',
    'Не удалось войти через Яндекс. Попробуйте ещё раз.': 'Could not sign in with Yandex. Try again.',
    'Проверяем доступ к Яндекс Диску…': 'Checking access to Yandex Disk…',
    'Удаляем настройки…': 'Removing settings…',
    'Сохраняем настройки…': 'Saving settings…',
    'Получаем код…': 'Getting the code…',
    'Нет связи. Повторяем…': 'No connection. Retrying…',
    'Вход подтверждён.': 'Signed in.',
    'Вход подтверждён': 'Signed in',
    'Вход через Яндекс отменён': 'Yandex sign-in canceled',
    'Слишком много попыток, подождите минуту.': 'Too many attempts. Wait a minute.',
    'Проверьте настройки QR-входа и попробуйте ещё раз.': 'Check the QR sign-in settings and try again.',
    'Яндекс не выдал код. Подождите минуту и попробуйте ещё раз.': 'Yandex did not issue a code. Wait a minute and try again.',
    'Не удалось получить код. Попробуйте ещё раз.': 'Could not get the code. Try again.',
    'Не удалось изменить настройки QR-входа.': 'Could not change the QR sign-in settings.',
    'Вставьте ClientID.': 'Enter the ClientID.',
    'Вставьте Client secret.': 'Enter the Client secret.',
    'Не удалось сохранить настройки QR-входа.': 'Could not save the QR sign-in settings.',
    'Сервер вернул неполные данные. Попробуйте ещё раз.': 'The server returned incomplete data. Try again.',
    'Яндекс не подтвердил вход. Попробуйте ещё раз.': 'Yandex did not confirm the sign-in. Try again.',
    'Не удалось прочитать подключение. Вернитесь на главный экран и откройте мастер снова.': 'Could not read the connection. Return to the home screen and open the setup again.',
    'Экран не обновился. Вернитесь на главный экран и обновите страницу.': 'The screen did not refresh. Return to the home screen and reload the page.',
    'Не удалось проверить данные — обновите страницу и попробуйте ещё раз.': 'Could not verify the data — reload the page and try again.',
    'Проверьте пароль приложения: сервер не принял данные.': 'Check the app password: the server rejected it.',
    'Проверьте логин: сервер не принял данные.': 'Check the login: the server rejected it.',
    'Неверный логин или пароль приложения. Если пароль создан только что, Яндекс активирует его через 2–3 часа.': 'Incorrect login or app password. If you just created the password, Yandex may take 2–3 hours to activate it.',
    'WebDAV недоступен — нужен Яндекс 360.': 'WebDAV is unavailable — Yandex 360 is required.',
    'Сервер не ответил — попробуйте ещё раз.': 'The server did not respond — try again.',
    'Не удалось проверить доступ к Яндекс Диску. Попробуйте ещё раз.': 'Could not verify access to Yandex Disk. Try again.',
    'Укажите логин.': 'Enter your login.',
    'Укажите пароль приложения.': 'Enter your app password.',
    'Тёмная тема': 'Dark theme',
    'Светлая тема': 'Light theme',

    /* account panel */
    'Проверяем доступ к Диску…': 'Checking access to the disk…',
    'Не удалось проверить доступ к Диску.': 'Could not check access to the disk.',
    'Нужно войти заново: Яндекс Диск не принял сохранённый доступ.': 'Sign in again: Yandex Disk did not accept the saved access.',
    'Доступ есть.': 'Access is available.',
    'Занятое место обновлено.': 'Used space updated.',
    'Доступно': 'Available',
    'Ошибка': 'Error',
    'не проверялось': 'not checked',
    'последние данные': 'last known data',
    'Войдите заново, чтобы увидеть занятое место.': 'Sign in again to see used space.',
    'Нажмите «Проверить», чтобы узнать занятое место.': 'Click “Check” to see used space.',
    'Свободное место на сервере неизвестно.': 'Free space on the server is unknown.',
    'Не удалось выйти из Яндекс Диска': 'Could not sign out of Yandex Disk',
    'Диск отключён': 'Disk disconnected',

    /* download flow */
    'Новое скачивание': 'New download',
    'Куда сохранить': 'Where to save',
    'Что скачать': 'What to download',
    'Сохранить на Umbrel': 'Save to Umbrel',
    'На уровень выше': 'Up one level',
    'Создать папку': 'Create folder',
    'Название папки': 'Folder name',
    'Создать': 'Create',
    'Отмена': 'Cancel',
    'Показать папки на сервере': 'Show folders on the server',
    'Папки и файлы диска': 'Disk folders and files',
    'Назад': 'Back',
    'Выбрать эту папку': 'Choose this folder',
    'Подключиться': 'Connect',
    'Доступ к облаку истёк — войдите и повторите скачивание.': 'Cloud access expired — sign in and retry the download.',
    'Перед скачиванием': 'Before downloading',
    'Сохранить папку': 'Save folder',
    'Продолжить здесь': 'Resume here',
    'Ранее скачанные файлы останутся в прежней папке.': 'Previously downloaded files will stay in the old folder.',
    'Папка только для чтения. Выберите другую.': 'The folder is read-only. Choose another one.',
    'Далее': 'Next',
    'Папка': 'Folder',
    'Загружаем папки…': 'Loading folders…',
    'Не удалось открыть папку': 'Could not open the folder',
    'В этой папке нет подпапок': 'There are no subfolders in this folder',
    'Сюда можно сохранить файлы или создать новую папку.': 'You can save files here or create a new folder.',
    'Введите название папки': 'Enter a folder name',
    'Название не может быть «.» или «..»': 'The name cannot be “.” or “..”',
    'В названии не может быть «/» или «\\»': 'The name cannot contain “/” or “\\”',
    'В названии есть недопустимые символы': 'The name contains invalid characters',
    'Название длиннее 255 символов': 'The name is longer than 255 characters',
    'Можно сохранить файлы сюда.': 'You can save files here.',
    'Папка с таким именем уже есть': 'A folder with that name already exists',
    'Входит в выбранную папку': 'Included in the selected folder',
    'Есть на сервере': 'Exists on the server',
    'Пустая папка на сервере': 'Empty folder on the server',
    'Выбрать всю папку?': 'Select the whole folder?',
    'Выбрать всю': 'Select all',
    'Скрыть папки внутри': 'Hide folders inside',
    'Показать папки внутри': 'Show folders inside',
    'Скрыть файлы': 'Hide files',
    'Показать файлы': 'Show files',
    'Проверка недоступна на этом сервере': 'Checking is unavailable on this server',
    'Не удалось проверить, что уже скачано.': 'Could not check what is already downloaded.',
    'Похоже, облако отключено. Проверьте подключение и повторите.': 'The cloud appears to be disconnected. Check the connection and try again.',
    'Не удалось загрузить папки': 'Could not load folders',
    'Файлы в корне диска': 'Files in the disk root',
    'Не удалось загрузить файлы': 'Could not load files',
    'Загружаем файлы…': 'Loading files…',
    'Диск пуст': 'The disk is empty',
    'В корне нет папок': 'There are no folders in the root',
    'Можно выбрать не больше 20 папок': 'You can select at most 20 folders',
    'Можно выбрать не больше 100 отдельных файлов': 'You can select at most 100 individual files',
    'Можно исключить до 20 папок': 'You can exclude up to 20 folders',
    'Подключение не найдено.': 'Connection not found.',
    'В папке нет файлов': 'There are no files in this folder',
    'Папка выбрана целиком — все файлы скачаются.': 'The whole folder is selected — all files will be downloaded.',
    'Выбрать все файлы': 'Select all files',
    'Выбрать папку': 'Select folder',
    'К папкам': 'Back to folders',
    'Можно выбирать любые папки.': 'You can select any folders.',
    'Выберите папки или файлы.': 'Select folders or files.',
    'Оценка не завершилась за 10 минут': 'The estimate did not finish within 10 minutes',
    'Не удалось оценить объём': 'Could not estimate the size',
    'Оценка ещё идёт': 'The estimate is still running',
    'Файлов не найдено — возможно, выбранные папки пусты.': 'No files found — the selected folders may be empty.',
    'Свернуть': 'Collapse',
    'Источник': 'Source',
    'Сохранить в': 'Save to',
    'Объём выбора': 'Selection size',
    'Изменить': 'Change',
    'Здесь уже идёт загрузка. Выберите другую папку.': 'A download is already running here. Choose another folder.',
    'Не удалось проверить папку сохранения.': 'Could not check the destination folder.',
    'Возможно, в ней уже есть файлы. Существующие файлы не будут перезаписаны — скачивание можно запустить.': 'It may already contain files. Existing files will not be overwritten — you can start the download.',
    'Папка уже содержит файлы.': 'The folder already contains files.',
    'Существующие файлы не будут перезаписаны. Для чистой копии выберите другую папку или перенесите старые файлы.': 'Existing files will not be overwritten. For a clean copy, choose another folder or move the old files.',
    'Запускаем…': 'Starting…',
    'Запускаем скачивание': 'Starting the download',
    'Параметры изменились — проверьте выбор и запустите снова': 'The parameters changed — review the selection and start again',
    'Проверяем, началось ли скачивание…': 'Checking whether the download started…',
    'Проверяем, началось ли скачивание': 'Checking whether the download started',
    'Не удалось подтвердить запуск. Проверьте «Сейчас»: возможно, задача уже началась.': 'Could not confirm the start. Check “Now”: the job may have already started.',
    'Скачивание уже запущено': 'Download already started',
    'Скачивание началось': 'Download started',
    'Доступ к облаку истёк. Войдите заново и повторите скачивание.': 'Cloud access expired. Sign in again and retry the download.',
    'Выберите папку на сервере и вернитесь к проверке.': 'Choose a folder on the server and return to the review.',
    'Свободного места не хватает. Измените папку или выбор.': 'Not enough free space. Change the folder or selection.',
    'Не удалось приостановить скачивание': 'Could not pause the download',
    'Не удалось продолжить скачивание': 'Could not resume the download',
    'Код скопирован.': 'Code copied.',
    'Выделите код и скопируйте вручную.': 'Select the code and copy it manually.',
    'Показаны уже скачанные': 'Showing already downloaded',
    'Уже скачанные скрыты': 'Already downloaded hidden',

    /* job cards / live files */
    'Папка сохранения': 'Save folder',
    'Не удалось скачать': 'Could not download',
    'Скопировать список': 'Copy list',
    'Убрать из списка': 'Remove from list',
    'Приостановить': 'Pause',
    'Продолжить': 'Resume',
    'Скачивание завершено': 'Download complete',
    'Скачивание не завершено': 'Download incomplete',
    'Проверьте место на сервере и повторите.': 'Check the server storage and try again.',
    'Скачивание приостановлено': 'Download paused',
    'Продолжите — скачанные файлы не будут скачаны снова.': 'Resume — downloaded files will not be downloaded again.',
    'Скачивание приостановлено не сразу': 'Download pause is taking longer',
    'Скачивание продолжено': 'Download resumed',
    'Список скопирован': 'List copied',
    'Не удалось скопировать': 'Could not copy',
    'Не удалось прочитать список файлов.': 'Could not read the file list.',
    'Читаем список файлов…': 'Reading the file list…',
    'Не удалось прочитать часть папок — список может быть неполным.': 'Could not read some folders — the list may be incomplete.',
    'Файлы ещё не появились. Список обновится автоматически.': 'Files have not appeared yet. The list will refresh automatically.',
    'В папке загрузки файлов не найдено.': 'No files found in the download folder.',
    'Файлы ещё не появились.': 'Files have not appeared yet.',
    'Загружаем…': 'Loading…',
    'Загрузить дальше': 'Load more',
    'В папке слишком много файлов — показаны не все.': 'The folder has too many files — not all are shown.',
    'Подробнее': 'Details',
    'Скрыть': 'Hide',

    /* server-originated messages shown in the UI */
    'Нужен вход в приложение.': 'App sign-in required.',
    'Ожидается JSON.': 'JSON expected.',
    'rclone недоступен': 'rclone is unavailable',
    'Скачивание не завершилось. Попробуйте продолжить или начать заново.': 'The download did not finish. Try to resume or start again.',
    'Не удалось подготовить подключение. Попробуйте ещё раз.': 'Could not prepare the connection. Try again.',
    'Не удалось подключиться к облаку. Проверьте адрес, логин и пароль.': 'Could not connect to the cloud. Check the address, login and password.',
    'Не удалось сохранить подключение. Попробуйте ещё раз.': 'Could not save the connection. Try again.',
    'Заполните адрес, логин и пароль приложения.': 'Fill in the address, login and app password.',
    'Вставьте полный JSON токена: access_token и refresh_token.': 'Paste the full token JSON: access_token and refresh_token.',
    'ID приложения': 'App ID',
    'Секрет приложения': 'App secret',
    'Адрес сервера': 'Server address',
    'Токен': 'Token',
    'Этот способ подключения пока не поддерживается.': 'This connection method is not supported yet.',
    'Укажите ID приложения.': 'Enter the app ID.',
    'Укажите ID приложения и код из браузера.': 'Enter the app ID and the code from the browser.',
    'Код из браузера состоит из семи цифр.': 'The code from the browser has seven digits.',
    'Подключение не найдено. Возможно, оно уже отключено.': 'Connection not found. It may already be disconnected.',
    'Сначала остановите скачивание из этого облака.': 'Stop the download from this cloud first.',
    'Не удалось отключить облако. Попробуйте ещё раз.': 'Could not disconnect the cloud. Try again.',
    'Нужно подключить облако заново': 'Reconnect the cloud',
    'Не удалось узнать занятое место в облаке. Попробуйте ещё раз.': 'Could not get the used cloud space. Try again.',
    'Не удалось прочитать список папок. Попробуйте проверить подключение ещё раз.': 'Could not read the folder list. Try checking the connection again.',
    'Скачивание только добавляет файлы. Файлы на Яндекс Диске не удаляются.': 'Downloads only add files. Files on Yandex Disk are not deleted.',
    'Этот ключ уже использован для другого скачивания. Возьмите новый ключ.': 'This key was already used for another download. Use a new key.',
    'Предыдущая попытка не подтверждена. Дождитесь связи с движком и продолжите скачивание.': 'The previous attempt was not confirmed. Wait for the engine connection and resume the download.',
    'По этому пути уже идёт скачивание. Дождитесь окончания или остановите его.': 'A download is already running at this path. Wait for it to finish or stop it.',
    'Не удалось начать скачивание. Попробуйте ещё раз.': 'Could not start the download. Try again.',
    'Скачивание не найдено. Обновите страницу.': 'Download not found. Reload the page.',
    'Состояние скачивания изменилось. Обновите список и попробуйте ещё раз.': 'The download state changed. Refresh the list and try again.',
    'Не удалось остановить скачивание. Обновите страницу и попробуйте снова.': 'Could not stop the download. Reload the page and try again.',
    'Диск этой загрузки отключён.': 'The disk for this download is disconnected.',
    'Не удалось подтвердить, что прошлая попытка остановлена. Проверьте связь с движком и повторите.': 'Could not confirm that the previous attempt was stopped. Check the engine connection and try again.',
    'Не удалось проверить, все ли файлы скачались': 'Could not verify that all files were downloaded',
    'Скачивание не подтверждено': 'Download not confirmed',
    'Папка остаётся занятой, пока движок не подтвердит остановку. Дождитесь восстановления связи или перезапуска движка.': 'The folder stays reserved until the engine confirms the stop. Wait for the connection to recover or the engine to restart.',
    'Скачались не все файлы': 'Not all files were downloaded',
    'Проверено только по размеру': 'Checked by size only',
    'Проверено только по размеру: облако не предоставляет хеши. Содержимое файлов не сверялось.': 'Checked by size only: the cloud provides no hashes. File contents were not compared.',
    'Проверка заняла слишком много времени': 'The check took too long',
    'Проверьте список файлов или повторите проверку позже.': 'Check the file list or try the check again later.',
    'Другая папка': 'Another folder',
    'Пропущено:': 'Missing:',
    'Отличается:': 'Different:',
    'Ошибок:': 'Errors:',
    'Проверьте связь с движком и повторите скачивание.': 'Check the engine connection and retry the download.',
    'Повторите: недостающие файлы будут скачаны, существующие — не перезаписаны. Если файл отличается, выберите другую папку.': 'Retry to download missing files; existing files are not overwritten. If a file differs, choose another folder.',
    'Нажмите «Продолжить»: недостающие файлы будут скачаны без перезаписи существующих.': 'Click “Resume”: missing files will be downloaded without overwriting existing ones.',
    'Не удалось продолжить. Проверьте состояние загрузки и выберите свободную папку.': 'Could not resume. Check the download state and choose a free folder.',
    'Не удалось продолжить скачивание. Возможно, облако отключено — подключите его заново.': 'Could not resume the download. The cloud may be disconnected — reconnect it.',
    'Проверить можно только завершённое, частичное или прерванное скачивание, и только один раз.': 'Only a finished, partial or interrupted download can be checked, and only once.',
    'Не удалось проверить файлы. Попробуйте ещё раз.': 'Could not verify the files. Try again.',
    'Нет активных скачиваний': 'No active downloads',
    'Скачивание': 'Download',
    'Проверьте путь в облаке.': 'Check the cloud path.',
    'Укажите папку в облаке без косой черты в начале.': 'Enter a cloud folder without a leading slash.',
    'Укажите полный путь на сервере, например /downloads.': 'Enter the full server path, for example /downloads.',
    'Эта папка ведёт за пределы доступной. Выберите другую.': 'This folder points outside the allowed area. Choose another one.',
    'Это файл, а не папка.': 'This is a file, not a folder.',
    'Не удалось проверить папку на сервере. Попробуйте ещё раз.': 'Could not check the folder on the server. Try again.',
    'Не удалось сохранить состояние. Обновите страницу и попробуйте снова.': 'Could not save the state. Reload the page and try again.',
    'Запрос слишком большой.': 'The request is too large.',
    'Не удалось прочитать запрос. Обновите страницу и попробуйте снова.': 'Could not read the request. Reload the page and try again.',
    'Код не подошёл или уже истёк. Получите новый код и попробуйте снова.': 'The code is incorrect or expired. Get a new code and try again.',
    'ID или секрет приложения не подошли. Проверьте их в настройках приложения на oauth.yandex.ru.': 'The app ID or secret is incorrect. Check them in the app settings at oauth.yandex.ru.',
    'У приложения не включён вход через Яндекс ID. Включите его в настройках приложения.': 'Yandex ID sign-in is not enabled for the app. Enable it in the app settings.',
    'Яндекс не принял код. Получите новый код и попробуйте снова.': 'Yandex rejected the code. Get a new code and try again.',
    'Укажите адрес сервера WebDAV, например https://webdav.yandex.ru.': 'Enter the WebDAV server address, for example https://webdav.yandex.ru.',
    'Адрес сервера слишком длинный.': 'The server address is too long.',
    'Проверьте адрес сервера: нужен полный адрес вида https://webdav.yandex.ru.': 'Check the server address: use a full address such as https://webdav.yandex.ru.',
    'Укажите публичный адрес сервера: адреса локальной сети и самого сервера не поддерживаются.': 'Enter a public server address: local network and server addresses are not supported.',
    'Этот сервер WebDAV не поддерживается. Укажите адрес Яндекс Диска.': 'This WebDAV server is not supported. Enter the Yandex Disk address.',
    'Укажите логин от Яндекс Диска.': 'Enter your Yandex Disk login.',
    'Пароль приложения слишком длинный.': 'The app password is too long.',
    'Токен слишком длинный.': 'The token is too long.',
    'Проверка заняла слишком много времени. Попробуйте ещё раз.': 'The check took too long. Try again.',
    'Не удалось проверить папки на сервере. Попробуйте ещё раз.': 'Could not check folders on the server. Try again.',
    'Не удалось проверить подключение. Попробуйте ещё раз.': 'Could not check the connection. Try again.',
    'Не удалось прочитать список файлов в облаке. Попробуйте ещё раз.': 'Could not read the file list in the cloud. Try again.',
    'Вставьте ID OAuth-приложения.': 'Enter the OAuth app ID.',
    'Вставьте секрет OAuth-приложения.': 'Enter the OAuth app secret.',
    'Ключи уже заданы на сервере. Измените их в окружении Cloud Ferry.': 'The keys are already set on the server. Change them in the Cloud Ferry environment.',
    'Ключи заданы в окружении Cloud Ferry и не удаляются из приложения.': 'The keys are set in the Cloud Ferry environment and cannot be removed from the app.',
    'Не удалось сохранить настройки входа. Попробуйте ещё раз.': 'Could not save the sign-in settings. Try again.',
    'Не удалось удалить настройки входа. Попробуйте ещё раз.': 'Could not remove the sign-in settings. Try again.',
    'Укажите число файлов от 1 до 100.': 'Enter a file count from 1 to 100.',
    'Укажите смещение от 0.': 'Enter an offset of 0 or more.',
    'Этот адрес принимает только POST.': 'This address accepts POST only.',
    'Ключ идемпотентности: от 8 до 128 символов — латинские буквы, цифры и символы . _ : -.': 'Idempotency key: 8 to 128 characters — Latin letters, digits and the . _ : - symbols.',
    'нет свободного места в папке назначения': 'no free space in the destination folder',
    'Вход по WebDAV выключен или недоступен. Включите WebDAV в настройках Яндекс Диска (обычно нужна подписка Яндекс 360) и попробуйте снова.': 'WebDAV sign-in is disabled or unavailable. Enable WebDAV in Yandex Disk settings (a Yandex 360 subscription is usually required) and try again.',
    'Токен без возможности обновления. Вставьте полный JSON из rclone: access_token и refresh_token.': 'Token cannot be refreshed. Paste the full JSON from rclone: access_token and refresh_token.',
    'Яндекс Диск не принял данные для входа. Проверьте логин и пароль приложения.': 'Yandex Disk rejected the credentials. Check the login and app password.',
    'Яндекс Диск не принял токен. Получите новый токен или войдите заново.': 'Yandex Disk rejected the token. Get a new token or sign in again.',
    'Проверка сейчас недоступна: сервис не отвечает. Попробуйте ещё раз через минуту.': 'Checking is unavailable right now: the service is not responding. Try again in a minute.',
    'Папка не найдена': 'Folder not found',
    'Не успели посчитать': 'Timed out',
    'Не удалось посчитать': 'Could not measure',
    'Не успели посчитать. Попробуйте ещё раз.': 'The measurement timed out. Try again.',
    'Облако сейчас не отвечает. Попробуйте ещё раз через минуту.': 'The cloud is not responding right now. Try again in a minute.',
    'Не удалось посчитать объём. Попробуйте ещё раз.': 'Could not measure the size. Try again.',
    'Укажите хотя бы одну папку в облаке.': 'Select at least one cloud folder.',
    'Папка не найдена. Выберите существующую папку и создайте новую внутри неё.': 'Folder not found. Choose an existing folder and create a new one inside it.',
    'Папка уже существует.': 'The folder already exists.',
    'Не удалось создать папку на сервере. Проверьте, что диск подключён.': 'Could not create the folder on the server. Check that the disk is connected.',
    'Папка не найдена. Возможно, её переименовали или удалили.': 'Folder not found. It may have been renamed or deleted.',
    'Папка на сервере недоступна. Проверьте, что диск подключён.': 'The folder on the server is unavailable. Check that the disk is connected.',
    'Не удалось прочитать папки в облаке. Попробуйте ещё раз.': 'Could not read folders in the cloud. Try again.',
    'Укажите либо одну папку, либо список папок и файлов.': 'Specify either one folder or a list of folders and files.',
    'Исключения применяются к целому диску.': 'Exclusions apply to the entire disk.',
    'Укажите папку в облаке.': 'Enter a cloud folder.',
    'Путь в облаке слишком длинный.': 'The cloud path is too long.',
    'В пути в облаке есть недопустимые символы.': 'The cloud path contains invalid characters.',
    'Укажите папку в облаке, а не весь Диск.': 'Enter a cloud folder, not the entire disk.',
    'Не удалось проверить папки в облаке.': 'Could not check folders in the cloud.',
    'Папка в облаке не найдена.': 'Folder not found in the cloud.',
    'Файл не найден в облаке.': 'File not found in the cloud.',
    'Облако не ответило вовремя. Попробуйте ещё раз.': 'The cloud did not respond in time. Try again.',
    'Папка не найдена в облаке. Возможно, её переименовали или удалили.': 'Folder not found in the cloud. It may have been renamed or deleted.',
    'Не удалось прочитать файлы в облаке. Попробуйте ещё раз.': 'Could not read files in the cloud. Try again.',
    'Укажите число файлов от 1 до 200.': 'Enter a file count from 1 to 200.',
    'Нужны ID и секрет приложения: без них Яндекс не выдаст код.': 'The app ID and secret are required: Yandex will not issue a code without them.',
    'Вход через Яндекс временно недоступен. Попробуйте другой способ.': 'Yandex sign-in is temporarily unavailable. Try another method.',
    'Слишком много одновременных входов. Завершите начатый или повторите через несколько минут.': 'Too many simultaneous sign-ins. Finish the current one or try again in a few minutes.',
    'Код устарел. Начните вход заново.': 'The code is outdated. Start the sign-in again.',
    'Этот вход уже завершён.': 'This sign-in is already complete.',
    'Нужен полный JSON токена из rclone: access_token и refresh_token. Одного access-токена недостаточно.': 'The full token JSON from rclone is required: access_token and refresh_token. An access token alone is not enough.',
    'Не удалось разобрать JSON токена. Вставьте полный JSON из rclone: access_token и refresh_token.': 'Could not parse the token JSON. Paste the full JSON from rclone: access_token and refresh_token.',
    'В JSON нет поля access_token. Вставьте полный JSON из rclone: access_token и refresh_token.': 'The JSON has no access_token field. Paste the full JSON from rclone: access_token and refresh_token.',
    'В JSON нет поля refresh_token. Нужен полный JSON из rclone: без refresh_token доступ не обновится.': 'The JSON has no refresh_token field. The full JSON from rclone is required: without refresh_token access cannot be refreshed.',
    'Приложение перезапустилось во время запуска скачивания.': 'The app restarted while starting the download.',
    'Приложение перезапустилось до начала скачивания.': 'The app restarted before the download started.',
    'Приложение перезапустилось во время скачивания.': 'The app restarted during the download.',
    'Не удалось начать скачивание.': 'Could not start the download.',
    'Не удалось подтвердить, что скачивание не запустилось.': 'Could not confirm that the download did not start.',
    'Скачивание не подтверждено': 'Download not confirmed',
    'Проверьте связь с движком и нажмите «Продолжить», чтобы проверить остановку.': 'Check the engine connection and click “Resume” to verify the stop.',
    'Скачивание прервалось: приложение перезапустилось.': 'The download was interrupted: the app restarted.',
    'Скачивание прервалось: движок не сообщает статус.': 'The download was interrupted: the engine is not reporting status.',
    'Часть файлов не скачалась.': 'Some files failed to download.',
    'Скачивание прервано': 'Download interrupted',
    'Нажмите «Продолжить» — скачанные файлы не будут скачаны снова.': 'Click “Resume” — downloaded files will not be downloaded again.',
    'Яндекс отключил этот способ входа': 'Yandex disabled this sign-in method',
    'Отключите облако и подключите его заново — по паролю приложения или через своё приложение в Яндекс ID.': 'Disconnect the cloud and connect it again — using an app password or your own Yandex ID app.',
    'Срок действия доступа истёк. Отключите облако и подключите его снова.': 'Access has expired. Disconnect the cloud and connect it again.',
    'Этот аккаунт Яндекса не подойдёт': 'This Yandex account will not work',
    'Для Диска нужен аккаунт с Яндекс Почтой.': 'Yandex Disk requires an account with Yandex Mail.',
    'Нужно снова войти в облако': 'Sign in to the cloud again',
    'Пароль приложения или доступ больше не действуют. Отключите облако и подключите его заново.': 'The app password or access is no longer valid. Disconnect the cloud and connect it again.',
    'Облако ограничило скорость': 'The cloud has rate-limited the transfer',
    'Подождите несколько минут и нажмите «Продолжить». Если повторится — уменьшите число одновременных файлов в настройках.': 'Wait a few minutes and click “Resume”. If it happens again, reduce the number of concurrent files in settings.',
    'Скачивание остановилось из-за лимита места': 'The download stopped due to the space limit',
    'Приложение останавливается, чтобы не занять весь диск. Освободите место и нажмите «Продолжить».': 'The app stops to avoid filling the entire disk. Free up space and click “Resume”.',
    'На сервере закончилось место': 'The server is out of space',
    'Освободите место или выберите папку на внешнем диске, затем нажмите «Продолжить».': 'Free up space or choose a folder on an external disk, then click “Resume”.',
    'Слишком длинное имя файла': 'File name is too long',
    'Файл с таким именем не помещается на сервер. Переименуйте его в облаке и нажмите «Продолжить».': 'A file with this name does not fit on the server. Rename it in the cloud and click “Resume”.',
    'В облаке нет свободного места': 'The cloud is out of space',
    'Освободите место в облаке и нажмите «Продолжить».': 'Free up space in the cloud and click “Resume”.',
    'Нет доступа к папке': 'No access to the folder',
    'Проверьте, что у подключения есть доступ к этой папке, или выберите другую.': 'Check that the connection has access to this folder, or choose another one.',
    'Проверьте папку в облаке: её могли переименовать или удалить.': 'Check the folder in the cloud: it may have been renamed or deleted.',
    'Нет связи с облаком': 'No connection to the cloud',
    'Проверьте интернет на сервере и нажмите «Продолжить». Скачанные файлы не будут скачаны снова.': 'Check the internet connection on the server and click “Resume”. Downloaded files will not be downloaded again.',

    /* preview / demo */
    'Cloud Ferry · демо': 'Cloud Ferry · demo',
    'демо': 'demo',
    'Демо входа через Яндекс': 'Yandex sign-in demo',
    'Используется учебный аккаунт.': 'A demo account is used.',
    'Подтвердить вход': 'Confirm sign-in',
    'Недоступно в демо': 'Unavailable in the demo',
    'Такая папка уже есть': 'A folder with that name already exists',
    'Задание не найдено': 'Job not found',
    'Папка занята другой загрузкой.': 'The folder is busy with another download.',
    'Выберите другую папку назначения.': 'Choose another destination folder.'
  };

  /* --- правила для динамических строк -------------------------------------- */

  const UNIT = { 'ТБ': 'TB', 'ГБ': 'GB', 'МБ': 'MB', 'КБ': 'KB', 'Б': 'B' };
  const MONTH = {
    'января': 'January', 'февраля': 'February', 'марта': 'March', 'апреля': 'April',
    'мая': 'May', 'июня': 'June', 'июля': 'July', 'августа': 'August',
    'сентября': 'September', 'октября': 'October', 'ноября': 'November', 'декабря': 'December'
  };

  const countNumber = (raw) => {
    const digits = String(raw).replace(/[\s\u00A0]/g, '');
    const value = Number(digits);
    return Number.isFinite(value) ? value : null;
  };
  const formatCount = (raw) => {
    const value = countNumber(raw);
    return value == null ? String(raw) : new Intl.NumberFormat('en-US').format(value);
  };
  const plural = (raw, one, many) => {
    const value = countNumber(raw);
    return `${formatCount(raw)} ${value === 1 ? one : many}`;
  };
  const convertNumber = (value) => String(value).replace(',', '.');

  const RULES = [
    /* noscript — при отключённом JavaScript браузер держит его содержимое
       текстом; переводим фразу внутри разметки. */
    [/Для работы Cloud Ferry нужен JavaScript\. Включите его в настройках браузера и обновите страницу\./g,
      () => 'Cloud Ferry requires JavaScript. Enable it in your browser settings and reload the page.'],
    /* Единицы и скорость: 3,2 ГБ → 3.2 GB, 8,5 МБ/с → 8.5 MB/s. */
    [/(\d+(?:[.,]\d+)?)[\s\u00A0]*(ТБ|ГБ|МБ|КБ|Б)(\/с)?(?![\u0400-\u04FF])/g,
      (match, number, unit, per) => `${convertNumber(number)} ${UNIT[unit]}${per ? '/s' : ''}`],
    /* Скорость приходит как готовое «8.5 MB» + «/с»: единица уже английская. */
    [/\/(с)(?![\u0400-\u04FF])/g, () => '/s'],

    /* «3,2 из 8,0 ГБ» и «28 ГБ из 100 ГБ»: число и предлог в одной строке. */
    [/(\d+),(\d+)\s+из\s+(\d+(?:\.\d+)?)\s*(TB|GB|MB|KB|B)/g,
      (match, a, b, total, unit) => `${a}.${b} of ${total} ${unit}`],
    [/(\d+(?:\.\d+)?)\s+из\s+(\d+(?:\.\d+)?)\s*(TB|GB|MB|KB|B)/g,
      (match, first, total, unit) => `${first} of ${total} ${unit}`],
    [/(\d[\d.,]*)\s*(TB|GB|MB|KB|B)\s+из\s+(\d[\d.,]*)/g,
      (match, first, unit, second) => `${first} ${unit} of ${second}`],

    /* Проценты: 40 % → 40%. */
    [/(\d+)\s+%/g, (match, value) => `${value}%`],

    /* Длительность: 2 ч 5 мин, ≈ 12 мин, 5 с. */
    [/(\d+)\s*ч(?:\s+(\d+)\s*мин)?/g,
      (match, hours, minutes) => minutes ? `${hours} h ${minutes} min` : `${hours} h`],
    [/(\d+)\s*мин/g, (match, minutes) => `${minutes} min`],
    [/(\d+)\s*с(?![\u0400-\u04FF])/g, (match, seconds) => `${seconds} s`],

    /* Даты: 30 ноября, 14:55 → November 30, 14:55. */
    [/(\d{1,2})[\s\u00A0]+(января|февраля|марта|апреля|мая|июня|июля|августа|сентября|октября|ноября|декабря)(?:,\s*(\d{1,2}:\d{2}))?/g,
      (match, day, month, time) => `${MONTH[month]} ${Number(day)}${time ? `, ${time}` : ''}`],
    [/^сегодня,\s*/, () => 'today, '],
    [/^последние данные,\s*(.+)$/, (match, rest) => `last known data, ${translateString(rest, 1)}`],

    /* Смешанные фразы с подстановкой: переводим оболочку, значение сохраняем. */
    [/^Выйти из аккаунта (.+)\?$/, (match, name) => `Sign out of ${name}?`],
    [/^Папка «(.+)» создана$/, (match, name) => `Folder “${name}” created`],
    [/^Выбрана вся папка «(.+)»$/, (match, name) => `Whole folder “${name}” selected`],
    [/^Скачать папку «(.+)»$/, (match, name) => `Download folder “${name}”`],
    [/^Скачать файл «(.+)»(?:,\s*(.+))?$/, (match, name, size) => `Download file “${name}”${size ? `, ${size}` : ''}`],
    [/^Файлы в «(.+)»$/, (match, name) => `Files in “${name}”`],
    [/^Показать файлы в папке «(.+)»$/, (match, name) => `Show files in “${name}”`],
    [/^Скрыть файлы в папке «(.+)»$/, (match, name) => `Hide files in “${name}”`],
    [/^Показать папки внутри «(.+)»$/, (match, name) => `Show folders inside “${name}”`],
    [/^Скрыть папки внутри «(.+)»$/, (match, name) => `Hide folders inside “${name}”`],
    [/^Выбрать всю папку «(.+)»\?$/, (match, name) => `Select the whole folder “${name}”?`],
    [/^Папка «(.+)» — входит в выбранную папку$/, (match, name) => `Folder “${name}” is included in the selected folder`],
    [/^Папка «(.+)»: часть содержимого выбрана\. Выбрать всю папку$/, (match, name) => `Folder “${name}”: some contents are selected. Select the whole folder`],
    [/^Весь диск, кроме (.+)$/, (match, rest) => `Entire disk except ${rest}`],

    /* Счётчик источника, вариант C. Оболочка одна и та же в сводке, карточке
       задания и тостах; имена папок и файлов в неё не попадают. */
    [/^Папок: ([\d\s\u00A0]+) · Отдельных файлов: ([\d\s\u00A0]+)$/,
      (match, folders, files) => `Folders: ${formatCount(folders)} · Individual files: ${formatCount(files)}`],
    [/^Папок: ([\d\s\u00A0]+)$/, (match, folders) => `Folders: ${formatCount(folders)}`],
    [/^Отдельных файлов: ([\d\s\u00A0]+)$/, (match, files) => `Individual files: ${formatCount(files)}`],

    /* Счётчики и лимиты — до общего правила склонений. */
    [/^Можно выбрать не больше (\d+) папок( за один раз)?\.?$/, (match, value, atTime) => `You can select at most ${value} folders${atTime ? ' at a time' : ''}.`],
    [/^Можно выбрать не больше (\d+) (?:отдельных )?файлов( за один раз)?\.?$/, (match, value, atTime) => `You can select at most ${value} files${atTime ? ' at a time' : ''}.`],
    [/^Можно исключить до (\d+) папок$/, (match, value) => `You can exclude up to ${value} folders`],
    [/^Можно посчитать не больше (\d+) папок за один раз\.$/, (match, value) => `You can measure at most ${value} folders at a time.`],
    [/^Показаны первые ([\d\s\u00A0]+) из ([\d\s\u00A0]+)\.$/, (match, shown, total) => `Showing the first ${formatCount(shown)} of ${formatCount(total)}.`],
    [/^Показаны первые ([\d\s\u00A0]+) файлов\. Остальные можно скачать вместе с диском\.$/, (match, shown) => `Showing the first ${formatCount(shown)} files. You can download the rest with the whole disk.`],
    [/^Показаны первые ([\d\s\u00A0]+) файлов\. Чтобы скачать всё, выберите папку\.$/, (match, shown) => `Showing the first ${formatCount(shown)} files. To download everything, select the folder.`],
    [/^Показаны первые ([\d\s\u00A0]+) папок$/, (match, shown) => `Showing the first ${formatCount(shown)} folders`],
    [/^Файлов: ([\d\s\u00A0]+) · показано ([\d\s\u00A0]+)$/, (match, total, shown) => `Files: ${formatCount(total)} · showing ${formatCount(shown)}`],
    [/^Файлов: ([\d\s\u00A0]+)$/, (match, total) => `Files: ${formatCount(total)}`],
    [/^Файлов в списке: ([\d\s\u00A0]+)$/, (match, total) => `Files in the list: ${formatCount(total)}`],
    [/^Не скачались: ([\d\s\u00A0]+)$/, (match, total) => `Failed to download: ${formatCount(total)}`],

    /* Общие единицы и склонения. */
    [/([\d]+(?:[\s\u00A0]\d{3})*)\s+(папка|папки|папок)(?![\u0400-\u04FF])/g, (match, value) => plural(value, 'folder', 'folders')],
    [/([\d]+(?:[\s\u00A0]\d{3})*)\s+(файл|файла|файлов)(?![\u0400-\u04FF])/g, (match, value) => plural(value, 'file', 'files')],

    /* Сводка, место и аккаунт. */
    [/^Занято\s+(.+)$/, (match, value) => `Used ${translateString(value, 1)}`],
    [/^Доступ есть\.\s*(.+)$/, (match, value) => `Access is available. ${translateString(value, 1)}`],
    [/^Не удалось проверить доступ\.\s*(.+)$/, (match, value) => `Could not check access. ${translateString(value, 1)}`],
    [/^Папка назначения:\s*(.+)$/, (match, value) => `Destination folder: ${value}`],
    [/^Свободно на сервере:\s*(.+)$/, (match, value) => `Free on the server: ${value}`],
    [/^Куда сохраняются файлы:\s*(.+)$/, (match, value) => `Files are saved to: ${value}`],
    [/^Объём:\s*(.+?)\s*·\s*(.+)$/, (match, files, size) => `Size: ${files} · ${size}`],
    [/^Не хватает\s+(.+)$/, (match, value) => `Short by ${value}`],
    [/^Свободно\s+(.+)\. Часть файлов уже может быть в этой папке\.$/, (match, value) => `Free ${value}. Some files may already be in this folder.`],

    /* Серверные ошибки с путями и лимитами. */
    [/^Пропущено: (\d+) · Отличается: (\d+)$/, (match, missing, differ) => `Missing: ${missing} · Different: ${differ}`],
    [/^Меню аккаунта (.+)$/, (match, name) => `Account menu ${name}`],
    [/^Пропущено: (\d+)$/, (match, missing) => `Missing: ${missing}`],
    [/^Отличается: (\d+)$/, (match, differ) => `Different: ${differ}`],
    [/^Ошибок: (\d+)$/, (match, errors) => `Errors: ${errors}`],
    [/^В эту папку (сохранять|создавать|открывать) нельзя\. Доступные папки: (.+)$/, (match, verb, paths) => {
      const action = verb === 'сохранять' ? 'save' : verb === 'создавать' ? 'create' : 'open';
      return `Cannot ${action} into this folder. Available folders: ${paths}`;
    }],
    [/^Папка в облаке не найдена: «(.+)»\.$/, (match, name) => `Folder not found in the cloud: “${name}”.`],
    [/^Файл не найден: «(.+)»\.$/, (match, name) => `File not found: “${name}”.`],
    [/^«(.+)» — это папка, а не файл\. Выберите файл\.$/, (match, name) => `“${name}” is a folder, not a file. Choose a file.`],
    [/^(Логин|Пароль приложения|ID приложения|Секрет приложения|Адрес сервера|Токен) слишком длинный\.$/, (match, label) => `${translateString(label)} is too long.`],
    [/^(Логин|Пароль приложения|ID приложения|Секрет приложения|Адрес сервера|Токен) содержит недопустимые символы\. Вставьте его заново\.$/, (match, label) => `${translateString(label)} contains invalid characters. Paste it again.`],
    [/^(Логин|Пароль приложения|ID приложения|Секрет приложения|Адрес сервера|Токен) содержит перевод строки или служебный символ\. Вставьте его одной строкой\.$/, (match, label) => `${translateString(label)} contains a line break or a service character. Paste it as a single line.`]
  ];

  /* aria-label кнопки карточки задания: «Приостановить · источник».
     Действие — UI; источник либо счётчик/«Весь диск» (тоже UI), либо имя
     пользователя. Для имени transfer-view.js ставит data-i18n-user-title,
     и хвост после « · » остаётся как есть. */
  const ATTRIBUTE_RULES = [
    [/^(Приостановить|Продолжить|Повторить|Убрать из списка|Pause|Resume|Retry|Remove from list) · (.+)$/,
      (match, action, name) => `${PHRASES[action] || action} · ${translateString(name)}`]
  ];

  /* Длинные точные фразы, которые могут оказаться в конце составной строки
     (путь + совет сервера). Проверяем только законченные фразы. */
  const SUFFIX_PHRASES = Object.keys(PHRASES)
    .filter((key) => key.length >= 18 && /\s/.test(key))
    .sort((a, b) => b.length - a.length);

  /* Пользовательские данные внутри составной строки: имя после «Выйти из
     аккаунта», содержимое «кавычек» (имена папок/файлов) и абсолютные пути.
     На время правил заменяем их маркерами, чтобы «3,2 ГБ» в имени файла не
     стало «3.2 GB», и возвращаем исходный текст в конце. */
  function maskUserData(value) {
    const saved = [];
    const put = (text) => {
      saved.push(text);
      return `\uE000${saved.length - 1}\uE001`;
    };
    let masked = value;
    masked = masked.replace(/^(Выйти из аккаунта )(.+)(\?)$/, (match, prefix, name, suffix) => prefix + put(name) + suffix);
    masked = masked.replace(/«([^»]*)»/g, (match, inner) => PHRASES[inner] ? match : `«${put(inner)}»`);
    masked = masked.replace(/(\/[^\n]*?)(?=\.\s| · |[»"”]|$)/g,
      (match) => (/^\/[^/]$/.test(match) ? match : put(match)));
    return {
      masked,
      restore: (text) => text.replace(/\uE000(\d+)\uE001/g, (match, index) => saved[Number(index)] ?? match)
    };
  }

  function translateString(value, depth = 0) {
    if (typeof value !== 'string' || !value || !CYRILLIC.test(value)) return value;
    const leading = (value.match(/^\s*/) || [''])[0];
    const trailing = (value.match(/\s*$/) || [''])[0];
    const core = value.slice(leading.length, value.length - trailing.length);
    if (!core || !CYRILLIC.test(core)) return value;
    const exact = PHRASES[core];
    if (exact) return leading + exact + trailing;

    const { masked, restore } = maskUserData(core);
    let out = masked;
    for (let pass = 0; pass < 4; pass += 1) {
      let next = out;
      for (const rule of RULES) next = next.replace(rule[0], rule[1]);
      if (next === out && depth < 2) {
        /* «Фотографии · /downloads/Фото. Приложение перезапустилось…»:
           переводим законченный серверный хвост после разделителя. */
        for (const key of SUFFIX_PHRASES) {
          if (next.endsWith(key) && next.length > key.length) {
            const head = next.slice(0, -key.length);
            if (/(?:^|[.!?·,]\s*)$/.test(head)) {
              next = translateString(head, depth + 1) + PHRASES[key];
              break;
            }
          }
        }
      }
      if (next === out) break;
      out = next;
    }
    /* Составные live-сообщения и тосты: «Скачивание приостановлено. 1 folder
       · /downloads/Photos», «Идёт скачивание: Photos». Переводим сегменты,
       разделённые точкой, «·» или двоеточием, и сохраняем пользовательские
       пути как есть. */
    if (depth < 2 && CYRILLIC.test(out) && /(?:\.\s+| · |:\s+(?!\d))/.test(out)) {
      const parts = out.split(/(\.\s+| · |:\s+(?!\d))/);
      let changed = false;
      for (let index = 0; index < parts.length; index += 1) {
        if (index % 2 === 1) continue;
        const translated = translateString(parts[index], depth + 1);
        if (translated !== parts[index]) {
          parts[index] = translated;
          changed = true;
        }
      }
      if (changed) out = parts.join('');
    }
    if (out !== core) return leading + restore(out) + trailing;
    return value;
  }

  /* Explicit templates for strings with user data. Placeholders are
     substituted after the template itself has been translated, so a folder
     named "Настройки" is never treated as a UI phrase. */
  function translateTemplate(template, values) {
    if (typeof template !== 'string') return '';
    const translated = lang === 'en' ? translateString(template) : template;
    if (!values) return translated;
    return translated.replace(/\{([A-Za-z0-9_]+)\}/g, (match, key) =>
      Object.prototype.hasOwnProperty.call(values, key) ? String(values[key]) : match);
  }

  /* Protect dynamic values inside a legacy composite message, then translate
     the surrounding UI text. Used for toasts that still build a whole string. */
  function translateWithData(value, data) {
    if (typeof value !== 'string' || !value) return '';
    if (lang !== 'en') return value;
    const saved = [];
    let masked = value;
    for (const item of data || []) {
      const text = String(item == null ? '' : item);
      if (!text) continue;
      const token = `\uE100${saved.length}\uE101`;
      saved.push(text);
      masked = masked.split(text).join(token);
    }
    let out = translateString(masked);
    out = out.replace(/\uE100(\d+)\uE101/g, (match, index) => saved[Number(index)] ?? match);
    return out;
  }

  function publicTranslate(value) {
    return lang === 'en' ? translateString(value) : value;
  }

  function translateAttribute(value, element) {
    if (typeof value !== 'string' || !CYRILLIC.test(value)) return value;
    if (element && element.hasAttribute && element.hasAttribute('data-i18n-user-title')) {
      const separator = value.indexOf(' · ');
      if (separator >= 0) {
        return translateString(value.slice(0, separator)) + value.slice(separator);
      }
    }
    for (const rule of ATTRIBUTE_RULES) {
      if (rule[0].test(value)) return value.replace(rule[0], rule[1]);
    }
    const direct = translateString(value);
    if (direct !== value && (!CYRILLIC.test(direct) || /[«»“”]/.test(value))) return direct;
    /* aria-label часто составной: «Приостановить · Название папки» или
       «40 %, Завершена». Переводим части, не трогая пользовательские пути.
       Точную фразу проверяем первой: запятая внутри обычного предложения
       не должна ломать перевод. */
    const partValue = (part) => translateString(part).replace(/(\d+)\s+%/g, '$1%');
    if (value.includes(' · ')) {
      const parts = value.split(' · ').map(partValue).join(' · ');
      if (parts !== value) return parts;
    }
    if (value.includes(', ')) {
      const parts = value.split(', ').map(partValue).join(', ');
      if (parts !== value) return parts;
    }
    return direct;
  }

  function translateFileDate(value) {
    const match = /^(\d{2})\.(\d{2})\.(\d{2})$/.exec(String(value).trim());
    if (!match) return '';
    return `${match[2]}/${match[1]}/${match[3]}`;
  }

  /* --- DOM ----------------------------------------------------------------- */

  let started = false;
  let observer = null;
  /* Собственные записи переводчика тоже приходят в MutationObserver. Без
     этой памяти строка с кириллическим именем пользователя переводилась бы
     повторно и правила чисел/единиц меняли бы имя. */
  const lastText = new WeakMap();
  const lastAttrs = new WeakMap();

  function isSkipped(element) {
    return !!(element && element.closest && element.closest(SKIP_SELECTOR));
  }

  function skipAttribute(element, name) {
    const list = element.getAttribute && element.getAttribute('data-i18n-skip-attr');
    return !!list && list.split(/\s+/).includes(name);
  }

  function translateTextNode(node) {
    if (!node || node.nodeType !== 3) return;
    const parent = node.parentElement;
    if (!parent || SKIP_TAGS.has(parent.tagName)) return;
    if (isSkipped(parent)) return;
    const value = node.nodeValue;
    if (!value) return;
    if (lastText.get(node) === value) return;
    if (parent.classList && parent.classList.contains('file-date')) {
      const date = translateFileDate(value);
      if (date && date !== value) {
        lastText.set(node, date);
        node.nodeValue = date;
      }
      return;
    }
    if (!CYRILLIC.test(value)) return;
    const next = translateString(value);
    if (next !== value) {
      lastText.set(node, next);
      node.nodeValue = next;
    }
  }

  function translateElement(element) {
    if (!element || element.nodeType !== 1) return;
    if (isSkipped(element)) return;
    let seen = lastAttrs.get(element);
    if (!seen) {
      seen = new Map();
      lastAttrs.set(element, seen);
    }
    for (const name of ATTRS) {
      if (!element.hasAttribute(name)) continue;
      if (skipAttribute(element, name)) continue;
      const value = element.getAttribute(name);
      if (seen.get(name) === value) continue;
      const next = translateAttribute(value, element);
      if (next !== value) {
        seen.set(name, next);
        element.setAttribute(name, next);
      }
    }
  }

  function translateNode(node) {
    if (!node) return;
    if (node.nodeType === 3) {
      translateTextNode(node);
      return;
    }
    if (node.nodeType !== 1 || SKIP_TAGS.has(node.tagName) || isSkipped(node)) return;
    translateElement(node);
    for (let child = node.firstChild; child; child = child.nextSibling) translateNode(child);
  }

  function handleMutations(mutations) {
    for (const mutation of mutations) {
      if (mutation.type === 'childList') {
        for (const node of mutation.addedNodes) translateNode(node);
      } else if (mutation.type === 'characterData') {
        translateTextNode(mutation.target);
      } else if (mutation.type === 'attributes') {
        translateElement(mutation.target);
      }
    }
  }

  function start() {
    if (started) return;
    started = true;
    translateNode(document.documentElement);
    syncLangControls();
    observer = new MutationObserver(handleMutations);
    observer.observe(document.documentElement, {
      childList: true,
      subtree: true,
      characterData: true,
      attributes: true,
      attributeFilter: ATTRS
    });
    document.documentElement.setAttribute('data-i18n-ready', 'en');
  }

  /* Переключатель языка — обычная делегированная кнопка. Он есть и в русском
     режиме: выбор «English» сохраняется и перезагружает страницу. */
  document.addEventListener('click', (event) => {
    const button = event.target && event.target.closest ? event.target.closest('[data-lang-value]') : null;
    if (button) setLang(button.getAttribute('data-lang-value'));
  });

  setDocumentLang(lang);
  syncLangControls();
  syncLanguageFromServer();
  global.CloudFerryI18n = {
    get lang() { return lang; },
    setLang,
    translate: publicTranslate,
    translateAttribute,
    format: translateTemplate,
    translateWithData,
    apply: start
  };

  if (lang !== 'en') return;

  if (document.readyState === 'loading') {
    document.addEventListener('DOMContentLoaded', start, { once: true });
  } else {
    start();
  }
})(window);
