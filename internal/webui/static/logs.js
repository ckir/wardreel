// Logs view: polls /api/v1/logs with a cursor and renders recent records.

const POLL_MS = 2000;
const MAX_ROWS = 2000;
const LEVELS = ['debug', 'info', 'warn', 'error'];
const COMPONENTS = ['main', 'manager', 'record', 'live', 'api', 'finalise', 'retention', 'recovery', 'framesource', 'logging'];

function levelClass(level) {
  switch (level) {
    case 'ERROR': return 'danger';
    case 'WARN': return 'warn';
    case 'DEBUG': return '';
    default: return 'ok';
  }
}

export async function mountLogsView(container, ctx) {
  const { el, clearEl, apiFetch } = ctx;
  let disposed = false;
  let paused = false;
  let after = 0;
  let timer = null;
  let pollSeq = 0;
  let rows = 0;

  const levelSel = el('select', {}, ...LEVELS.map((l) => el('option', { value: l, text: l })));
  levelSel.value = 'info';
  const cameraSel = el('select', {}, el('option', { value: '', text: 'All cameras' }));
  const componentSel = el('select', {},
    el('option', { value: '', text: 'All components' }),
    ...COMPONENTS.map((c) => el('option', { value: c, text: c })));
  const pauseBtn = el('button', { type: 'button', text: 'Pause' });
  const droppedBadge = el('span', { className: 'badge warn', style: 'display:none' });
  const fileLink = el('a', { href: '/api/v1/logs/file', download: 'wardreel.log', text: 'Download log file', style: 'display:none' });
  const errBox = el('div', { className: 'alert error', style: 'display:none' });
  const list = el('div', { className: 'log-list mono' });

  function resetList() {
    pollSeq++;
    after = 0;
    rows = 0;
    clearEl(list);
    poll();
  }

  function appendRow(node) {
    list.appendChild(node);
    rows++;
    while (rows > MAX_ROWS && list.firstChild) {
      list.removeChild(list.firstChild);
      rows--;
    }
  }

  function renderEntry(e) {
    const attrs = e.attrs ? Object.entries(e.attrs) : [];
    const detail = el('div', { className: 'log-attrs', style: 'display:none' },
      ...attrs.map(([k, v]) => el('div', {}, el('span', { className: 'muted', text: `${k}=` }), el('span', { text: v }))),
      e.request_id ? el('div', {}, el('span', { className: 'muted', text: 'request_id=' }), el('span', { text: e.request_id })) : null,
    );
    const row = el('div', {
      className: 'log-row',
      onclick: () => { detail.style.display = detail.style.display === 'none' ? '' : 'none'; },
    },
      el('span', { className: 'log-time muted', text: new Date(e.time).toLocaleTimeString() }),
      el('span', { className: `badge ${levelClass(e.level)}`, text: e.level }),
      el('span', { className: 'log-comp muted', text: e.component || '' }),
      el('span', { className: 'log-cam', text: e.camera || '' }),
      el('span', { className: 'log-msg', text: e.msg }),
    );
    const wrap = el('div', {}, row, attrs.length || e.request_id ? detail : null);
    appendRow(wrap);
  }

  async function poll() {
    clearTimeout(timer);
    if (disposed) return;
    const mySeq = pollSeq;
    if (!paused) {
      const params = new URLSearchParams({ after: String(after), level: levelSel.value, limit: '1000' });
      if (cameraSel.value) params.set('camera', cameraSel.value);
      if (componentSel.value) params.set('component', componentSel.value);
      try {
        const res = await apiFetch(`/api/v1/logs?${params}`);
        if (disposed || mySeq !== pollSeq) return;
        errBox.style.display = 'none';
        if (after > 0 && res.oldest_seq > after + 1) {
          appendRow(el('div', { className: 'log-gap muted', text: `… ${res.oldest_seq - after - 1} older lines no longer held …` }));
        }
        for (const e of res.entries) {
          renderEntry(e);
        }
        if (res.entries.length > 0) {
          after = res.entries[res.entries.length - 1].seq;
          list.scrollTop = list.scrollHeight;
        } else if (res.last_seq > after) {
          after = res.last_seq; // nothing matched; skip past it
        }
        const dropped = res.dropped.stderr + res.dropped.file;
        droppedBadge.style.display = dropped > 0 ? '' : 'none';
        droppedBadge.textContent = `${dropped} lines dropped`;
      } catch (err) {
        if (disposed || mySeq !== pollSeq) return;
        errBox.style.display = '';
        errBox.textContent = err.message;
      }
    }
    if (!disposed && mySeq === pollSeq) {
      timer = setTimeout(poll, POLL_MS);
    }
  }

  pauseBtn.addEventListener('click', () => {
    paused = !paused;
    pauseBtn.textContent = paused ? 'Resume' : 'Pause';
    if (!paused) poll();
  });
  for (const sel of [levelSel, cameraSel, componentSel]) {
    sel.addEventListener('change', resetList);
  }

  clearEl(container);
  container.appendChild(el('div', { className: 'page-header' },
    el('h1', { text: 'Logs' }),
    el('div', { className: 'action-row' }, droppedBadge, fileLink),
  ));
  container.appendChild(el('div', { className: 'card' },
    el('div', { className: 'form-row' },
      el('div', { className: 'field' }, el('label', { text: 'Minimum level' }), levelSel),
      el('div', { className: 'field' }, el('label', { text: 'Camera' }), cameraSel),
      el('div', { className: 'field' }, el('label', { text: 'Component' }), componentSel),
      el('div', { className: 'field' }, el('label', { text: ' ' }), pauseBtn),
    ),
    errBox,
    list,
  ));

  try {
    const [cams, sys] = await Promise.all([
      apiFetch('/api/v1/cameras?include_removed=true'),
      apiFetch('/api/v1/system'),
    ]);
    if (disposed) return () => {};
    for (const cam of cams) {
      cameraSel.appendChild(el('option', { value: cam.id, text: cam.name ? `${cam.name} (${cam.id})` : cam.id }));
    }
    fileLink.style.display = sys.log_file ? '' : 'none';
  } catch (err) {
    errBox.style.display = '';
    errBox.textContent = err.message;
  }

  poll();

  const cleanup = () => {
    disposed = true;
    clearTimeout(timer);
  };
  if (typeof ctx.onDispose === 'function') {
    ctx.onDispose(cleanup);
  }
  return cleanup;
}
