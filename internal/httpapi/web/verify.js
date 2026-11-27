(() => {
  "use strict";

  const $ = (id) => document.getElementById(id);
  const body = document.body;
  const state = { accounts: [], jobs: [], system: null, health: null };
  let requestCount = 0;
  let selectedAccountID = "";
  let busy = false;

  const isFile = location.protocol === "file:";
  if (isFile) {
    $("file-warning").hidden = false;
  }

  function text(node, value) {
    node.textContent = value == null ? "" : String(value);
    return node;
  }

  function lines(id) {
    return ($(id).value || "")
      .split(/\r?\n/)
      .map((item) => item.trim())
      .filter(Boolean);
  }

  function account() {
    return state.accounts.find((item) => item.id === selectedAccountID) || null;
  }

  function setRunStatus(value, tone = "") {
    const node = $("run-status");
    text(node, value);
    node.dataset.tone = tone;
  }

  function setBusy(value) {
    busy = value;
    for (const button of document.querySelectorAll("button")) {
      if (button.id === "clear") continue;
      button.disabled = value;
    }
    body.setAttribute("aria-busy", value ? "true" : "false");
  }

  function statusClass(status, expected) {
    if (!status) return "bad";
    if (expected.includes(status)) return "ok";
    if (status >= 500) return "bad";
    return "warn";
  }

  function shortJSON(value) {
    if (value == null) return "";
    const raw = typeof value === "string" ? value : JSON.stringify(value);
    if (!raw) return "";
    return raw.length > 1200 ? raw.slice(0, 1200) + "…" : raw;
  }

  function pretty(value) {
    if (value == null) return "";
    if (typeof value === "string") return value;
    try {
      return JSON.stringify(value, null, 2);
    } catch {
      return String(value);
    }
  }

  function addResult({ name, method, path, status, ms, expected, result, error }) {
    requestCount += 1;
    $("result-count").textContent = requestCount + " " + plural(requestCount, "запрос", "запроса", "запросов");
    $("results-empty").hidden = true;

    const details = document.createElement("details");
    details.className = "result";

    const summary = document.createElement("summary");
    const badge = document.createElement("span");
    const tone = statusClass(status, expected);
    badge.className = "badge " + tone;
    const dot = document.createElement("span");
    dot.className = "dot";
    badge.append(dot, document.createTextNode(status ? String(status) : "сеть"));
    const nameNode = document.createElement("span");
    nameNode.className = "name";
    text(nameNode, name);
    const meta = document.createElement("span");
    meta.className = "meta";
    text(meta, method + " " + path + " · " + Math.round(ms) + " мс");
    summary.append(badge, nameNode, meta);
    details.append(summary);

    const pre = document.createElement("pre");
    const payload = {
      expected: expected,
      status: status || null,
      durationMs: Math.round(ms),
      error: error || undefined,
      response: result === undefined ? undefined : result,
    };
    text(pre, pretty(payload));
    details.append(pre);
    $("results").prepend(details);
  }

  function plural(n, one, few, many) {
    const mod10 = n % 10;
    const mod100 = n % 100;
    if (mod10 === 1 && mod100 !== 11) return one;
    if (mod10 >= 2 && mod10 <= 4 && (mod100 < 12 || mod100 > 14)) return few;
    return many;
  }

  async function request(name, method, path, options = {}) {
    const expected = options.expected || [200];
    const started = performance.now();
    const headers = { Accept: "application/json" };
    const init = { method, headers, credentials: "same-origin" };
    if (options.body !== undefined) {
      headers["Content-Type"] = "application/json";
      init.body = JSON.stringify(options.body);
    }

    setRunStatus(name + "…");
    try {
      const response = await fetch(path, init);
      const raw = await response.text();
      const ms = performance.now() - started;
      let result = raw;
      if (raw) {
        try {
          result = JSON.parse(raw);
        } catch {
          result = raw;
        }
      }
      addResult({
        name,
        method,
        path,
        status: response.status,
        ms,
        expected,
        result: options.hideBody ? undefined : result,
      });
      setRunStatus(name + ": " + response.status, expected.includes(response.status) ? "ok" : "warn");
      return { ok: response.ok, status: response.status, result };
    } catch (error) {
      addResult({
        name,
        method,
        path,
        status: 0,
        ms: performance.now() - started,
        expected,
        error: String(error && error.message ? error.message : error),
      });
      setRunStatus(name + ": сеть недоступна", "bad");
      return { ok: false, status: 0, error };
    }
  }

  function setBadge(status, label, tone) {
    $("server-badge").className = "badge " + (tone || "");
    $("server-badge-text").textContent = label;
    $("m-rclone").textContent = status || "—";
  }

  function applyHealth(health) {
    const result = health && health.result;
    const apiOK = !!(health && health.ok);
    const engineOK = !!(result && result.ok === true);
    if (result && result.version) $("m-version").textContent = result.version;
    if (!apiOK) {
      setBadge("недоступен", "API не отвечает", "bad");
      $("m-rclone").textContent = "—";
      return;
    }
    if (engineOK) {
      setBadge(result.rclone || "rclone ok", "API и rclone доступны", "ok");
      $("m-rclone").textContent = result.rclone || "ok";
      return;
    }
    setBadge("нет", "API доступен, rclone недоступен", "warn");
    $("m-rclone").textContent = "недоступен";
  }

  async function loadState(record = true) {
    const path = "/api/state";
    const response = record
      ? await request("Состояние", "GET", path)
      : await silentGet(path);
    if (!response || !response.ok || !response.result) return false;

    const data = response.result;
    state.accounts = Array.isArray(data.accounts) ? data.accounts : [];
    state.jobs = Array.isArray(data.jobs) ? data.jobs : [];
    if (!state.accounts.some((item) => item.id === selectedAccountID)) {
      selectedAccountID = state.accounts.length ? state.accounts[state.accounts.length - 1].id : "";
    }
    renderAccounts();
    renderState(data);
    $("m-accounts").textContent = String(state.accounts.length);
    $("m-jobs").textContent = String(state.jobs.length);
    if (!$("dest").value) {
      $("dest").value = data.downloads || (state.system && state.system.downloads) || "";
    }
    return true;
  }

  async function silentGet(path) {
    try {
      const response = await fetch(path, { headers: { Accept: "application/json" }, credentials: "same-origin" });
      const raw = await response.text();
      let result = raw;
      try { result = JSON.parse(raw); } catch { result = raw; }
      return { ok: response.ok, status: response.status, result };
    } catch (error) {
      return { ok: false, status: 0, error };
    }
  }

  async function loadSystem(record = true) {
    const path = "/api/system";
    const response = record
      ? await request("Система", "GET", path)
      : await silentGet(path);
    if (!response || !response.ok || !response.result) return false;
    state.system = response.result;
    $("m-version").textContent = response.result.version || "—";
    if (!$("dest").value && response.result.downloads) {
      $("dest").value = response.result.downloads;
    }
    renderState();
    return true;
  }

  function renderAccounts() {
    const select = $("account");
    select.replaceChildren();
    if (!state.accounts.length) {
      select.append(new Option("— нет счетов —", ""));
      selectedAccountID = "";
      return;
    }
    for (const item of state.accounts) {
      const label = [item.name || item.login || item.id, item.status === "needs-auth" ? "· нужен вход" : ""].filter(Boolean).join(" ");
      select.append(new Option(label, item.id));
    }
    select.value = selectedAccountID;
  }

  function renderState(data) {
    const node = $("state-view");
    node.replaceChildren();
    if (!state.accounts.length && !state.jobs.length) {
      node.className = "empty";
      text(node, "Аккаунтов и задач пока нет. Подключение можно проверить на главной странице приложения.");
      return;
    }
    node.className = "";

    if (state.accounts.length) {
      const title = document.createElement("h3");
      text(title, "Аккаунты");
      node.append(title);
      const list = document.createElement("div");
      list.className = "results";
      for (const item of state.accounts) {
        const row = document.createElement("div");
        row.className = "metric";
        const name = document.createElement("div");
        name.className = "v";
        text(name, item.name || item.id);
        const meta = document.createElement("div");
        meta.className = "k";
        text(meta, [item.provider || "", item.status || "", item.login || ""].filter(Boolean).join(" · "));
        row.append(name, meta);
        list.append(row);
      }
      node.append(list);
    }

    const title = document.createElement("h3");
    text(title, "Последние задачи");
    title.style.marginTop = "16px";
    node.append(title);
    if (!state.jobs.length) {
      const empty = document.createElement("p");
      empty.className = "empty";
      text(empty, "Задач пока нет.");
      node.append(empty);
      return;
    }
    const list = document.createElement("div");
    list.className = "results";
    for (const job of state.jobs.slice(0, 8)) {
      const row = document.createElement("div");
      row.className = "metric";
      const name = document.createElement("div");
      name.className = "v";
      text(name, (job.dest || "—") + " · " + (job.status || ""));
      const meta = document.createElement("div");
      meta.className = "k";
      const bytes = job.stats ? job.stats.bytes : 0;
      const total = job.stats ? job.stats.totalBytes : 0;
      text(meta, [job.id, job.errorTitle || "", total ? Math.round((bytes / total) * 100) + "%" : ""].filter(Boolean).join(" · "));
      row.append(name, meta);
      list.append(row);
    }
    node.append(list);
  }

  async function refresh() {
    if (isFile) {
      setRunStatus("Откройте страницу через приложение, не как file://", "bad");
      return;
    }
    if (busy) return;
    setBusy(true);
    try {
      setRunStatus("Обновляю состояние…");
      await loadState();
      await loadSystem();
      const health = await silentGet("/api/healthz");
      state.health = health.result;
      applyHealth(health);
      setRunStatus(health.ok ? "Состояние обновлено" : "API не отвечает", health.ok ? "ok" : "bad");
    } finally {
      setBusy(false);
    }
  }

  function requireAccount() {
    const current = account();
    if (!current) {
      setRunStatus("Сначала выберите аккаунт", "warn");
      return null;
    }
    return current;
  }

  function sourceBody(current) {
    const body = { accountId: current.id };
    const paths = lines("cloud-paths");
    const files = lines("cloud-files");
    if (paths.length) body.sourcePaths = paths;
    if (files.length) body.sourceFiles = files;
    if (!paths.length && !files.length) {
      body.sourcePaths = [];
      body.sourceFiles = [];
    }
    return body;
  }

  function requireDest() {
    const value = ($("dest").value || "").trim();
    if (!value) {
      setRunStatus("Укажите папку на сервере", "warn");
      return "";
    }
    return value;
  }

  async function runSafe() {
    if (isFile) {
      setRunStatus("Откройте страницу через приложение, не как file://", "bad");
      return;
    }
    if (busy) return;
    setBusy(true);
    try {
      const health = await request("Healthz", "GET", "/api/healthz", { expected: [200] });
      state.health = health.result;
      applyHealth(health);
      await request("Readyz", "GET", "/api/readyz", { expected: [200, 503] });
      await loadState();
      await loadSystem();
      await request("Widget", "GET", "/api/widget", { expected: [200] });
      await request("Yandex OAuth", "GET", "/api/oauth/yandex/status", { expected: [200] });

      let path = ($("dest").value || "").trim();
      if (!path && state.system && state.system.downloads) path = state.system.downloads;
      if (path) {
        await request("Папки сервера", "GET", "/api/fs/dirs?path=" + encodeURIComponent(path), { expected: [200] });
      }
      const current = account();
      if (current) {
        await request("Папки в облаке", "GET", "/api/accounts/" + encodeURIComponent(current.id) + "/folders", { expected: [200] });
        await request("Файлы в облаке", "GET", "/api/accounts/" + encodeURIComponent(current.id) + "/files?limit=50", { expected: [200] });
      }
      setRunStatus("Безопасные проверки завершены", "ok");
    } finally {
      setBusy(false);
    }
  }

  async function listFolders() {
    const current = requireAccount();
    if (!current) return;
    const path = lines("cloud-paths")[0] || "";
    await request("Папки в облаке", "GET", "/api/accounts/" + encodeURIComponent(current.id) + "/folders?path=" + encodeURIComponent(path));
  }

  async function listFiles() {
    const current = requireAccount();
    if (!current) return;
    const path = lines("cloud-paths")[0] || "";
    const limit = Math.max(1, Math.min(200, Number($("limit").value) || 50));
    await request("Файлы в облаке", "GET", "/api/accounts/" + encodeURIComponent(current.id) + "/files?path=" + encodeURIComponent(path) + "&limit=" + limit);
  }

  async function loadSizes() {
    const current = requireAccount();
    if (!current) return;
    const paths = lines("cloud-paths");
    if (!paths.length) {
      setRunStatus("Укажите хотя бы один путь в облаке", "warn");
      return;
    }
    await request("Размеры папок", "POST", "/api/cloud/sizes", { body: { accountId: current.id, paths }, expected: [200] });
  }

  async function loadExisting() {
    const current = requireAccount();
    if (!current) return;
    const dest = requireDest();
    if (!dest) return;
    const paths = lines("cloud-paths");
    if (!paths.length) {
      setRunStatus("Для проверки «уже на сервере» нужен список папок", "warn");
      return;
    }
    await request("Уже на сервере", "POST", "/api/jobs/existing", {
      body: { accountId: current.id, destPath: dest, sourcePaths: paths },
      expected: [200],
    });
  }

  async function runPreflight() {
    const current = requireAccount();
    if (!current) return;
    const dest = requireDest();
    if (!dest) return;
    const payload = sourceBody(current);
    payload.destPath = dest;
    await request("Оценка объёма", "POST", "/api/preflight", { body: payload, expected: [200, 400, 502] });
  }

  async function createJob() {
    const current = requireAccount();
    if (!current) return;
    if (!$("allow-create").checked) {
      setRunStatus("Поставьте галочку разрешения на запуск", "warn");
      return;
    }
    const dest = requireDest();
    if (!dest) return;
    const payload = sourceBody(current);
    payload.destPath = dest;
    payload.mode = "copy";
    payload.clientToken = "verify-" + Date.now() + "-" + Math.random().toString(36).slice(2, 10);
    const response = await request("Создать загрузку", "POST", "/api/jobs", { body: payload, expected: [200, 201] });
    const job = response && response.result;
    if (job && job.id) {
      $("job-id").value = job.id;
      setRunStatus("Создана задача " + job.id, "ok");
      await loadState();
    }
  }

  function jobID() {
    const id = ($("job-id").value || "").trim();
    if (!id) setRunStatus("Укажите ID задачи", "warn");
    return id;
  }

  async function stopJob() {
    const id = jobID();
    if (!id) return;
    await request("Остановить", "POST", "/api/jobs/" + encodeURIComponent(id) + "/stop", { body: {}, expected: [200, 409, 404, 502] });
    await loadState();
  }

  async function resumeJob() {
    const id = jobID();
    if (!id) return;
    await request("Продолжить", "POST", "/api/jobs/" + encodeURIComponent(id) + "/resume", { body: {}, expected: [200, 409, 404, 502] });
    await loadState();
  }

  async function checkJob() {
    const id = jobID();
    if (!id) return;
    await request("Проверить файлы", "POST", "/api/jobs/" + encodeURIComponent(id) + "/check", { body: {}, expected: [200, 409, 404, 502] });
    await loadState();
  }

  $("account").addEventListener("change", (event) => {
    selectedAccountID = event.target.value;
    const current = account();
    if (current && (!state.system || !$("dest").value)) {
      $("dest").value = (state.system && state.system.downloads) || "";
    }
  });
  $("run-safe").addEventListener("click", runSafe);
  $("refresh").addEventListener("click", refresh);
  $("clear").addEventListener("click", () => {
    $("results").replaceChildren();
    const empty = document.createElement("p");
    empty.className = "empty";
    empty.id = "results-empty";
    text(empty, "Здесь появятся проверки.");
    $("results").append(empty);
    requestCount = 0;
    $("result-count").textContent = "0 запросов";
    setRunStatus("Результаты очищены");
  });
  $("folders").addEventListener("click", listFolders);
  $("files").addEventListener("click", listFiles);
  $("sizes").addEventListener("click", loadSizes);
  $("existing").addEventListener("click", loadExisting);
  $("preflight").addEventListener("click", runPreflight);
  $("create-job").addEventListener("click", createJob);
  $("stop-job").addEventListener("click", stopJob);
  $("resume-job").addEventListener("click", resumeJob);
  $("check-job").addEventListener("click", checkJob);

  // Safe read-only metadata on load. It does not start any transfer.
  if (!isFile) {
    refresh();
  } else {
    setBadge("file://", "нужен адрес приложения", "warn");
    setRunStatus("Откройте страницу через приложение", "warn");
  }
})();
