'use strict';

function jobProgressText(job) {
  const stats = job.stats || {};
  let size = '';
  if (job.status === 'done') {
    const total = Number(stats.totalBytes) || Number(stats.bytes) || 0;
    size = total > 0 ? humanBytes(total) : '';
  } else if (Number(stats.totalBytes) > 0) {
    size = humanPair(stats.bytes, stats.totalBytes);
  } else if (Number(stats.bytes) > 0) {
    size = humanBytes(stats.bytes);
  }
  return size;
}

function renderJobList(jobs) {
  const list = $('#job-list');
  const stale = new Map(Array.from(list.children, row => [row.dataset.id, row]));
  for (const job of jobs) {
    let row = stale.get(job.id);
    stale.delete(job.id);
    if (!row) {
      row = document.createElement('article');
      row.className = 'cell cell--now job-row';
      row.dataset.id = job.id;
      row.innerHTML = `<div class="task-head">${icon('folder')}<h2></h2><button class="btn btn--secondary" type="button"></button></div>
        <div class="now-body"><div class="progress job-progress" role="progressbar" aria-valuemin="0" aria-valuemax="100"><i></i></div><div class="task-stats"><span class="task-size"></span><button class="btn btn--link job-files-toggle" type="button" data-action="job-files" aria-expanded="false" hidden></button><span class="task-state"></span></div><div class="job-error"></div><button type="button" class="btn btn--link destination-link" data-action="change-dest" hidden>Папка сохранения</button><div class="job-files" hidden></div></div>`;
      list.append(row);
    }
    const paths = [...jobSourcePaths(job), ...jobSourceFiles(job)];
    const title = job.excludedFolders?.length ? wholeDiskLabel(job.excludedFolders) : paths.length === 1 ? shortPath(paths[0]) : jobSourceLabel(job);
    /* Заголовок — имя источника только при одном пути и без исключений.
       Счётчик и «Весь диск» остаются UI-строками и должны переводиться. */
    const titleIsUserData = !job.excludedFolders?.length && paths.length === 1;
    const heading = row.querySelector('h2');
    heading.textContent = title;
    heading.toggleAttribute('data-i18n-skip', titleIsUserData);
    const button = row.querySelector('button');
    button.toggleAttribute('data-i18n-user-title', titleIsUserData);
    const paused = PAUSED_STATUSES.includes(job.status);
    const failed = job.status === 'failed';
    const partial = job.status === 'partial';
    const done = job.status === 'done';
    const latestCheck = jobLatestCheck(job);
    const partialDiffers = partial && Number(latestCheck.differ) > 0;
    const retry = failed || (partial && !partialDiffers);
    const label = done ? 'Убрать из списка'
      : partialDiffers ? 'Другая папка'
      : paused ? (retry ? 'Повторить' : 'Продолжить')
      : 'Приостановить';
    const buttonLabel = label + ' · ' + title;
    if (button.getAttribute('aria-label') !== buttonLabel) button.setAttribute('aria-label', buttonLabel);
    // A manual check can change the action while the status stays partial.
    const renderKey = `${job.status}:${partialDiffers ? 'differ' : 'same'}`;
    if (row.dataset.status !== renderKey) {
      row.dataset.status = renderKey;
      /* Пока идёт проверка или подтверждение остановки, повторных действий
         нет: Resume для этих статусов сервер всё равно отклонит. */
      button.hidden = job.status === 'verifying' || job.status === 'stopping' || (failed && job.launchUncertain);
      button.dataset.id = job.id;
      button.dataset.action = done ? 'dismiss-job'
        : partialDiffers ? 'change-dest'
        : paused ? 'resume'
        : 'stop';
      button.title = label;
      button.innerHTML = icon(done ? 'close' : partialDiffers ? 'folder' : paused ? 'resume' : 'pause');
      /* В очереди кнопка остаётся доступной — пауза сработает, — но
         aria-busy честно говорит, что запуск ещё не завершён. */
      button.setAttribute('aria-busy', job.status === 'queued' ? 'true' : 'false');
      const change = row.querySelector('.destination-link');
      change.hidden = !paused || job.mode === 'sync' || !!job.launchUncertain;
      change.dataset.id = job.id;
      const error = row.querySelector('.job-error');
      error.hidden = !(failed || partial || !!job.warning);
      error.classList.toggle('is-warning', !failed && !partial && !!job.warning);
      if (failed) error.innerHTML = escapeHtml(job.errorAdvice || job.errorTitle || 'Не удалось скачать') + failureListMarkup(job.failures || [], job.failureCount || 0) +
        (job.failureCount ? `<button class="btn btn--quiet" data-action="copy-failures" data-id="${escapeHtml(job.id)}">Скопировать список</button>` : '');
      else if (partial) {
        const check = latestCheck;
        const counts = [];
        if (Number(check.missingOnDst) > 0) counts.push(`Пропущено: ${Number(check.missingOnDst)}`);
        if (Number(check.differ) > 0) counts.push(`Отличается: ${Number(check.differ)}`);
        if (Number(check.broken) > 0) counts.push(`Ошибок: ${Number(check.broken)}`);
        error.innerHTML = escapeHtml(job.errorAdvice || job.errorTitle || 'Скачались не все файлы') +
          (counts.length ? `<span class="job-error-counts">${counts.join(' · ')}</span>` : '');
      } else if (job.warning) {
        error.textContent = job.warning;
      }
    }
    /* Пока движок готовится или пересканирует облако, полоса показывает, что
       работа идёт, а старый процент остаётся видимым и приглушённым. */
    const preparing = jobPreparing(job);
    const percent = shownPercent(job);
    const known = done || Number(job.stats?.totalBytes) > 0 || percent > 0;
    const stateText = jobStateText(job);
    const progress = row.querySelector('.job-progress');
    if (titleIsUserData) progress.setAttribute('data-i18n-skip-attr', 'aria-label');
    else progress.removeAttribute('data-i18n-skip-attr');
    progress.setAttribute('aria-label', title);
    progress.classList.toggle('progress--prepare', preparing);
    progress.querySelector('i').style.width = `${known ? percent : 0}%`;
    if (known) progress.setAttribute('aria-valuenow', String(percent));
    else progress.removeAttribute('aria-valuenow');
    const valueText = [known ? `${percent} %` : '', stateText].filter(Boolean).join(', ');
    if (valueText) progress.setAttribute('aria-valuetext', valueText);
    else progress.removeAttribute('aria-valuetext');
    const facts = row.querySelectorAll('.task-stats span');
    facts[0].textContent = jobProgressText(job);
    facts[1].textContent = stateText;
    const filesToggle = row.querySelector('.job-files-toggle');
    if (filesToggle) {
      /* Список файлов бесполезен только пока идёт сверка: остальным статусам
         он доступен, включая активную загрузку. */
      filesToggle.hidden = job.status === 'verifying';
      filesToggle.dataset.id = job.id;
      const expanded = filesToggle.getAttribute('aria-expanded') === 'true' && !filesToggle.hidden;
      filesToggle.innerHTML = `${icon('chevron', 'job-files-chevron')}${expanded ? 'Скрыть' : 'Подробнее'}`;
      syncJobFilesRow(job, row);
    }
  }
  jobs.forEach((job, index) => {
    const row = list.children[index];
    if (row && row.dataset.id !== job.id) {
      const target = list.querySelector(`[data-id="${cssEscape(job.id)}"]`);
      if (target) list.insertBefore(target, row);
    }
  });
  for (const row of stale.values()) {
    const hadFocus = row.contains(document.activeElement);
    releaseJobFiles(row.dataset.id);
    row.remove();
    if (hadFocus) {
      const target = list.querySelector('button:not([hidden])') || visibleStartButton();
      target?.focus({ preventScroll: true });
    }
  }
  list.hidden = !jobs.length;
}
