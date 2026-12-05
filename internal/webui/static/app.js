import { mountLiveGrid } from '/live.js';
import { mountCameraView } from '/timeline.js';
import { mountZonesView } from '/zones.js';
import { mountLogsView } from '/logs.js';

const rootEl = document.getElementById('app');

class ApiError extends Error {
  constructor(status, message, retryAfter = null) {
    super(message);
    this.status = status;
    this.retryAfter = retryAfter;
  }
}

function el(tag, attrs = {}, ...children) {
  const node = document.createElement(tag);
  if (attrs) {
    for (const [key, val] of Object.entries(attrs)) {
      if (val === undefined || val === null) continue;
      if (key === 'className') {
        node.className = val;
      } else if (key === 'text') {
        node.textContent = String(val);
      } else if (key === 'value') {
        node.value = val;
      } else if (key === 'checked') {
        node.checked = Boolean(val);
      } else if (key === 'disabled') {
        node.disabled = Boolean(val);
      } else if (key === 'readOnly') {
        node.readOnly = Boolean(val);
      } else if (key === 'required') {
        node.required = Boolean(val);
      } else if (key === 'controls') {
        node.controls = Boolean(val);
      } else if (key === 'preload') {
        node.preload = String(val);
      } else if (key === 'style' && typeof val === 'string') {
        node.setAttribute('style', val);
      } else if (key.startsWith('on') && typeof val === 'function') {
        node.addEventListener(key.slice(2).toLowerCase(), val);
      } else {
        node.setAttribute(key, String(val));
      }
    }
  }
  for (const child of children.flat()) {
    if (child === undefined || child === null || child === false) continue;
    if (child instanceof Node) {
      node.appendChild(child);
    } else {
      node.appendChild(document.createTextNode(String(child)));
    }
  }
  return node;
}

function clearEl(node) {
  while (node.firstChild) {
    node.removeChild(node.firstChild);
  }
}

function formatBytes(bytes) {
  const n = Number(bytes);
  if (!Number.isFinite(n) || n < 0) return '0 B';
  if (n < 1024) return `${n} B`;
  const units = ['KiB', 'MiB', 'GiB', 'TiB'];
  let val = n;
  let idx = -1;
  while (val >= 1024 && idx < units.length - 1) {
    val /= 1024;
    idx++;
  }
  return `${val.toFixed(val >= 100 ? 0 : 1)} ${units[idx]}`;
}

function formatBitrate(bps) {
  const n = Number(bps);
  if (!Number.isFinite(n) || n <= 0) return '0 bps';
  if (n >= 1_000_000) return `${(n / 1_000_000).toFixed(2)} Mbps`;
  if (n >= 1_000) return `${(n / 1_000).toFixed(0)} kbps`;
  return `${n} bps`;
}

function formatTimeLocal(isoStr) {
  if (!isoStr) return '';
  const d = new Date(isoStr);
  if (Number.isNaN(d.getTime())) return String(isoStr);
  return d.toLocaleString();
}

let toastTimer = null;
let toastEl = null;
function showToast(message, kind = 'ok') {
  if (toastEl && toastEl.parentNode) {
    toastEl.parentNode.removeChild(toastEl);
  }
  clearTimeout(toastTimer);
  toastEl = el('div', { className: `toast ${kind}`, text: message });
  document.body.appendChild(toastEl);
  toastTimer = setTimeout(() => {
    if (toastEl && toastEl.parentNode) {
      toastEl.parentNode.removeChild(toastEl);
    }
    toastEl = null;
  }, 4000);
}

// Application state
let eventSource = null;
let sseBadgeEl = null;
const cameraStatuses = new Map();
let latestSystemSummary = null;
const statusListeners = new Set();
let activeCleanup = null;
let routeSeq = 0;
const activeModalClosers = new Set();
let navMountEl = null;
let viewMountEl = null;
let authState = { setup_required: false, authenticated: false };

function subscribeStatus(fn) {
  statusListeners.add(fn);
  return () => statusListeners.delete(fn);
}

function getCameraStatus(id) {
  return cameraStatuses.get(id) || null;
}

function notifyStatusListeners(ev) {
  for (const fn of [...statusListeners]) {
    try {
      fn(ev);
    } catch {
      // Keep other subscribers running.
    }
  }
}

function setSSEState(text, kind) {
  if (!sseBadgeEl) return;
  sseBadgeEl.className = `badge ${kind}`;
  sseBadgeEl.textContent = text;
}

function closeSSE() {
  if (eventSource) {
    eventSource.close();
    eventSource = null;
  }
}

function startSSE() {
  closeSSE();
  if (typeof EventSource === 'undefined') return;
  setSSEState('Events: Connecting...', 'warn');
  const es = new EventSource('/api/v1/events/stream');
  eventSource = es;

  es.onopen = () => {
    if (eventSource !== es) return;
    setSSEState('Events: Live', 'ok');
  };
  es.onerror = async () => {
    if (eventSource !== es) return;
    if (typeof EventSource !== 'undefined' && es.readyState === EventSource.CLOSED) {
      setSSEState('Events: Disconnected', 'danger');
      try {
        const st = await apiFetch('/api/v1/auth/status', { skipAuthRedirect: true });
        if (eventSource !== es) return;
        if (!st || !st.authenticated) {
          handleUnauthorized();
        } else {
          setSSEState('Events: Disconnected', 'danger');
        }
      } catch {
        if (eventSource !== es) return;
        setSSEState('Events: Disconnected', 'danger');
      }
      return;
    }
    setSSEState('Events: Reconnecting', 'warn');
  };

  const handleSnapshot = (rawEvent) => {
    if (eventSource !== es) return;
    try {
      const payload = JSON.parse(rawEvent.data);
      if (payload.system) latestSystemSummary = payload.system;
      if (payload.cameras && typeof payload.cameras === 'object') {
        const presentIds = new Set(Object.keys(payload.cameras));
        for (const id of [...cameraStatuses.keys()]) {
          if (!presentIds.has(id)) {
            cameraStatuses.delete(id);
          }
        }
        for (const [id, st] of Object.entries(payload.cameras)) {
          cameraStatuses.set(id, st);
        }
      }
      setSSEState('Events: Live', 'ok');
      notifyStatusListeners(payload);
    } catch {
      // Ignore malformed event data.
    }
  };

  es.addEventListener('status', handleSnapshot);
  es.addEventListener('system_status', handleSnapshot);
  es.addEventListener('camera_status', (rawEvent) => {
    if (eventSource !== es) return;
    try {
      const payload = JSON.parse(rawEvent.data);
      if (payload.camera_id && payload.status) {
        cameraStatuses.set(payload.camera_id, payload.status);
      }
      setSSEState('Events: Live', 'ok');
      notifyStatusListeners(payload);
    } catch {
      // Ignore malformed event data.
    }
  });
}

function closeAllModals() {
  for (const closeFn of [...activeModalClosers]) {
    try {
      closeFn();
    } catch {
      // Ignore modal close errors during teardown.
    }
  }
  activeModalClosers.clear();
  if (typeof document.querySelectorAll === 'function') {
    for (const backdrop of [...document.querySelectorAll('.modal-backdrop')]) {
      if (backdrop.parentNode) {
        backdrop.parentNode.removeChild(backdrop);
      }
    }
  }
}

function teardownActiveView() {
  closeAllModals();
  if (activeCleanup) {
    try {
      activeCleanup();
    } catch {
      // Ignore view teardown errors.
    }
    activeCleanup = null;
  }
  if (viewMountEl) {
    clearEl(viewMountEl);
  }
}

function handleUnauthorized() {
  routeSeq++;
  closeSSE();
  closeAllModals();
  teardownActiveView();
  cameraStatuses.clear();
  latestSystemSummary = null;
  authState = { setup_required: false, authenticated: false };
  renderAuthView();
}

async function apiFetch(url, options = {}) {
  const fetchOpts = {
    method: options.method || 'GET',
    credentials: 'same-origin',
    headers: { ...(options.headers || {}) },
  };
  if (options.signal) {
    fetchOpts.signal = options.signal;
  }
  if (options.body !== undefined) {
    fetchOpts.body = typeof options.body === 'string'
      ? options.body
      : JSON.stringify(options.body);
    if (!fetchOpts.headers['Content-Type']) {
      fetchOpts.headers['Content-Type'] = 'application/json';
    }
  }

  const res = await fetch(url, fetchOpts);
  if (res.status === 401 && !options.skipAuthRedirect) {
    handleUnauthorized();
    throw new ApiError(401, 'Session expired. Please sign in again.');
  }

  const ct = res.headers.get('Content-Type') || '';
  let data = null;
  if (ct.includes('application/json')) {
    try {
      data = await res.json();
    } catch {
      data = null;
    }
  }

  if (!res.ok) {
    const msg = (data && data.error) ? data.error : `Request failed (${res.status})`;
    throw new ApiError(res.status, msg, res.headers.get('Retry-After'));
  }
  return data;
}

const ctx = {
  el,
  clearEl,
  apiFetch,
  navigate,
  getCameraStatus,
  subscribeStatus,
  showToast,
  formatBytes,
  formatBitrate,
  formatTimeLocal,
  onUnauthorized: handleUnauthorized,
  getSystemSummary: () => latestSystemSummary,
};

function navigate(toPath, replace = false) {
  if (replace) {
    history.replaceState(null, '', toPath);
  } else if (window.location.pathname !== toPath) {
    history.pushState(null, '', toPath);
  }
  renderRoute();
}

function renderAuthView() {
  closeSSE();
  teardownActiveView();
  navMountEl = null;
  viewMountEl = null;
  clearEl(rootEl);

  const errorBox = el('div', { className: 'alert error', style: 'display:none' });
  const setErr = (msg) => {
    if (!msg) {
      errorBox.style.display = 'none';
      errorBox.textContent = '';
    } else {
      errorBox.style.display = '';
      errorBox.textContent = msg;
    }
  };

  if (authState.setup_required) {
    const codeInput = el('input', { type: 'text', required: true, autocomplete: 'off', placeholder: 'Paste console setup code' });
    const passInput = el('input', { type: 'password', required: true, autocomplete: 'new-password', placeholder: 'Choose admin password' });
    const confirmInput = el('input', { type: 'password', required: true, autocomplete: 'new-password', placeholder: 'Confirm admin password' });
    const submitBtn = el('button', { type: 'submit', className: 'primary', text: 'Complete Setup' });

    const form = el('form', {
      className: 'form-grid',
      onsubmit: async (e) => {
        e.preventDefault();
        setErr('');
        if (passInput.value !== confirmInput.value) {
          setErr('Passwords do not match.');
          return;
        }
        submitBtn.disabled = true;
        try {
          await apiFetch('/api/v1/auth/setup', {
            method: 'POST',
            skipAuthRedirect: true,
            body: {
              code: codeInput.value.trim(),
              password: passInput.value,
            },
          });
          authState = { setup_required: false, authenticated: true };
          startAuthenticatedShell();
        } catch (err) {
          setErr(err.message);
        } finally {
          submitBtn.disabled = false;
        }
      },
    },
      el('div', { className: 'field' }, el('label', { text: 'One-Time Setup Code' }), codeInput),
      el('div', { className: 'field' }, el('label', { text: 'Administrator Password' }), passInput),
      el('div', { className: 'field' }, el('label', { text: 'Confirm Password' }), confirmInput),
      submitBtn,
    );

    rootEl.appendChild(el('div', { className: 'auth-wrap' },
      el('div', { className: 'card auth-card' },
        el('h1', { text: 'wardreel Setup' }),
        el('p', { className: 'muted', text: 'Enter the one-time setup code printed by wardreel at startup.' }),
        errorBox,
        form,
      ),
    ));
    return;
  }

  const passInput = el('input', { type: 'password', required: true, autocomplete: 'current-password', placeholder: 'Administrator password' });
  const submitBtn = el('button', { type: 'submit', className: 'primary', text: 'Sign in' });

  const form = el('form', {
    className: 'form-grid',
    onsubmit: async (e) => {
      e.preventDefault();
      setErr('');
      submitBtn.disabled = true;
      try {
        await apiFetch('/api/v1/auth/login', {
          method: 'POST',
          skipAuthRedirect: true,
          body: { password: passInput.value },
        });
        authState = { setup_required: false, authenticated: true };
        startAuthenticatedShell();
      } catch (err) {
        setErr(err.message);
      } finally {
        submitBtn.disabled = false;
      }
    },
  },
    el('div', { className: 'field' }, el('label', { text: 'Password' }), passInput),
    submitBtn,
  );

  rootEl.appendChild(el('div', { className: 'auth-wrap' },
    el('div', { className: 'card auth-card' },
      el('h1', { text: 'wardreel' }),
      el('p', { className: 'muted', text: 'Sign in to access cameras and recordings.' }),
      errorBox,
      form,
    ),
  ));
}

function updateNavActive(pathname) {
  if (!navMountEl) return;
  const links = navMountEl.querySelectorAll('.nav-link');
  for (const a of links) {
    const target = a.getAttribute('href');
    const isActive =
      (target === '/live' && (pathname === '/' || pathname === '/live')) ||
      (target === '/cameras' && (pathname === '/cameras' || pathname.startsWith('/cameras/') || pathname.startsWith('/zones/'))) ||
      (target === '/system' && pathname === '/system') ||
      (target === '/logs' && pathname === '/logs');
    a.classList.toggle('active', isActive);
  }
}

function startAuthenticatedShell() {
  clearEl(rootEl);

  const navLink = (href, label) => el('a', {
    href,
    className: 'nav-link',
    text: label,
    onclick: (e) => {
      e.preventDefault();
      navigate(href);
    },
  });

  navMountEl = el('nav', { className: 'nav-links' },
    navLink('/live', 'Live'),
    navLink('/cameras', 'Cameras'),
    navLink('/system', 'System'),
    navLink('/logs', 'Logs'),
  );

  sseBadgeEl = el('span', { className: 'badge', text: 'Events: Idle' });

  const logoutBtn = el('button', {
    type: 'button',
    text: 'Sign out',
    onclick: async () => {
      try {
        await apiFetch('/api/v1/auth/logout', { method: 'POST', skipAuthRedirect: true });
      } catch {
        // Proceed to sign-out state even if session already expired.
      }
      handleUnauthorized();
    },
  });

  const topbar = el('header', { className: 'topbar' },
    el('div', { className: 'topbar-left' },
      el('a', {
        href: '/live',
        className: 'brand',
        text: 'wardreel',
        onclick: (e) => {
          e.preventDefault();
          navigate('/live');
        },
      }),
      navMountEl,
    ),
    el('div', { className: 'topbar-right' },
      sseBadgeEl,
      logoutBtn,
    ),
  );

  viewMountEl = el('main', { className: 'main-content' });
  rootEl.appendChild(topbar);
  rootEl.appendChild(viewMountEl);

  startSSE();
  renderRoute();
}

function safeDecodeRouteParam(raw) {
  try {
    return decodeURIComponent(raw);
  } catch {
    return '';
  }
}

async function renderRoute() {
  if (!authState.authenticated || !viewMountEl) return;
  const seq = ++routeSeq;
  teardownActiveView();
  if (seq !== routeSeq || !authState.authenticated) return;

  const pathname = window.location.pathname || '/';
  if (pathname.startsWith('/cameras/') && !safeDecodeRouteParam(pathname.slice('/cameras/'.length))) {
    navigate('/cameras', true);
    return;
  }
  if (pathname.startsWith('/zones/') && !safeDecodeRouteParam(pathname.slice('/zones/'.length))) {
    navigate('/cameras', true);
    return;
  }

  updateNavActive(pathname);

  const routeContainer = el('div', { className: 'route-view' });
  viewMountEl.appendChild(routeContainer);

  const disposeSet = new Set();
  let routeDisposed = false;
  const runDispose = () => {
    if (routeDisposed) return;
    routeDisposed = true;
    for (const fn of [...disposeSet]) {
      try {
        fn();
      } catch {
        // Ignore view teardown errors.
      }
    }
  };
  const routeCtx = {
    ...ctx,
    onDispose(fn) {
      if (typeof fn !== 'function') return;
      if (routeDisposed) {
        try {
          fn();
        } catch {
          // Ignore view teardown errors.
        }
        return;
      }
      disposeSet.add(fn);
    },
  };
  activeCleanup = runDispose;

  let cleanup = null;
  if (pathname === '/' || pathname === '/live') {
    cleanup = await mountLiveGrid(routeContainer, routeCtx);
  } else if (pathname === '/cameras') {
    cleanup = await mountCamerasView(routeContainer, routeCtx);
  } else if (pathname.startsWith('/cameras/')) {
    const id = safeDecodeRouteParam(pathname.slice('/cameras/'.length));
    cleanup = await mountCameraView(routeContainer, routeCtx, id);
  } else if (pathname.startsWith('/zones/')) {
    const id = safeDecodeRouteParam(pathname.slice('/zones/'.length));
    cleanup = await mountZonesView(routeContainer, routeCtx, id);
  } else if (pathname === '/system') {
    cleanup = await mountSystemView(routeContainer, routeCtx);
  } else if (pathname === '/logs') {
    cleanup = await mountLogsView(routeContainer, routeCtx);
  } else {
    cleanup = await mountLiveGrid(routeContainer, routeCtx);
  }

  if (seq !== routeSeq || !authState.authenticated) {
    runDispose();
    if (typeof cleanup === 'function' && !disposeSet.has(cleanup)) {
      try {
        cleanup();
      } catch {
        // Ignore cleanup errors for superseded routes.
      }
    }
    if (routeContainer.parentNode) {
      routeContainer.parentNode.removeChild(routeContainer);
    }
    return;
  }

  activeCleanup = () => {
    runDispose();
    if (typeof cleanup === 'function' && !disposeSet.has(cleanup)) {
      cleanup();
    }
  };
}

// =========================================================================
// Cameras Management View
// =========================================================================

function buildTestRTSPURL(rawURL, username, password) {
  const trimmed = rawURL.trim();
  if (!username && !password) return trimmed;
  try {
    const u = new URL(trimmed);
    if (!u.username && username) {
      u.username = username;
    }
    if (!u.password && password) {
      u.password = password;
    }
    return u.toString();
  } catch {
    return trimmed;
  }
}

async function mountCamerasView(container, appCtx) {
  let disposed = false;
  let cameras = [];
  let loadSeq = 0;
  const cardRefs = new Map();

  function updateCardStatus(camId, st) {
    const refs = cardRefs.get(camId);
    if (!refs) return;

    if (refs.cam && refs.cam.removed) {
      refs.connBadge.style.display = '';
      refs.connBadge.className = 'badge warn';
      refs.connBadge.textContent = 'Removed';
      refs.recVal.textContent = 'removed';
      refs.motionVal.textContent = 'removed';
      refs.mediaVal.textContent = 'Removed — recordings only';
      refs.countersVal.textContent = 'Reconnects: 0 | Dropped: 0 | FFmpeg restarts: 0';
      clearEl(refs.alertsBox);
      return;
    }

    if (refs.cam && !refs.cam.enabled) {
      refs.connBadge.style.display = 'none';
      refs.connBadge.className = 'badge';
      refs.connBadge.textContent = '';
      refs.recVal.textContent = 'disabled';
      refs.motionVal.textContent = 'disabled';
      refs.mediaVal.textContent = 'Camera disabled';
      refs.countersVal.textContent = 'Reconnects: 0 | Dropped: 0 | FFmpeg restarts: 0';
      clearEl(refs.alertsBox);
      return;
    }

    refs.connBadge.style.display = '';
    const connected = !!(st && st.connected);
    refs.connBadge.className = `badge ${connected ? 'ok' : 'danger'}`;
    refs.connBadge.textContent = connected ? 'Connected' : 'Disconnected';

    const recState = (st && st.recording_state) || 'unknown';
    let recText = recState;
    if (st && st.fallback_started_at) {
      recText += ` (since ${formatTimeLocal(st.fallback_started_at)}, ${formatBytes(st.fallback_bytes)})`;
    }
    refs.recVal.textContent = recText;

    const motionText = st
      ? (st.motion_reason ? `${st.motion_state} (${st.motion_reason})` : (st.motion_state || 'unknown'))
      : 'unknown';
    refs.motionVal.textContent = motionText;

    const streamParts = [];
    if (st && st.codec) streamParts.push(st.codec.toUpperCase());
    if (st && st.width && st.height) streamParts.push(`${st.width}x${st.height}`);
    if (st && st.bitrate_bps) streamParts.push(formatBitrate(st.bitrate_bps));
    if (st && st.audio_codec) streamParts.push(`Audio: ${st.audio_codec}`);
    if (st && st.has_b_frames) streamParts.push('B-frames');
    refs.mediaVal.textContent = streamParts.join(' | ') || 'No stream info';

    refs.countersVal.textContent = st
      ? `Reconnects: ${st.reconnects} | Dropped: ${st.motion_frames_dropped} | FFmpeg restarts: ${st.ffmpeg_restarts}`
      : 'Reconnects: 0 | Dropped: 0 | FFmpeg restarts: 0';

    clearEl(refs.alertsBox);
    if (st && st.last_error) {
      refs.alertsBox.appendChild(el('div', { className: 'alert error', text: `Last error: ${st.last_error}` }));
    }
    if (st && Array.isArray(st.warnings) && st.warnings.length > 0) {
      for (const w of st.warnings) {
        refs.alertsBox.appendChild(el('div', { className: 'alert warn', text: `Warning: ${w}` }));
      }
    }
  }

  function openCameraModal(existingCam = null) {
    const isEdit = !!existingCam;
    const mainExisting = (existingCam && existingCam.streams || []).find((s) => s.role === 'main') || {};
    const subExisting = (existingCam && existingCam.streams || []).find((s) => s.role === 'sub') || null;

    const formErr = el('div', { className: 'alert error', style: 'display:none' });
    const setFormErr = (msg) => {
      formErr.style.display = msg ? '' : 'none';
      formErr.textContent = msg || '';
    };

    const idInput = el('input', {
      type: 'text',
      value: existingCam ? existingCam.id : '',
      required: true,
      readOnly: isEdit,
      disabled: isEdit,
      placeholder: 'front-door',
    });
    const nameInput = el('input', {
      type: 'text',
      value: existingCam ? existingCam.name : '',
      placeholder: 'Front Door',
    });
    const enabledInput = el('input', {
      type: 'checkbox',
      checked: existingCam ? existingCam.enabled : true,
    });

    const recordModeSelect = el('select', {},
      el('option', { value: 'continuous', text: 'continuous' }),
      el('option', { value: 'motion', text: 'motion' }),
    );
    recordModeSelect.value = existingCam ? existingCam.record_mode : 'continuous';

    const fallbackModeSelect = el('select', {},
      el('option', { value: 'continuous', text: 'continuous' }),
      el('option', { value: 'pause', text: 'pause' }),
    );
    fallbackModeSelect.value = existingCam ? existingCam.fallback_mode : 'continuous';

    const motionModeSelect = el('select', {},
      el('option', { value: 'full', text: 'full' }),
      el('option', { value: 'keyframe', text: 'keyframe' }),
      el('option', { value: 'disabled', text: 'disabled' }),
    );
    motionModeSelect.value = existingCam ? existingCam.motion_mode : 'full';

    const retAgeInput = el('input', { type: 'number', min: 0, value: existingCam ? existingCam.retention_max_age_sec : 0 });
    const retBytesInput = el('input', { type: 'number', min: 0, value: existingCam ? existingCam.retention_max_bytes : 0 });
    const fallbackAgeInput = el('input', { type: 'number', min: 0, value: existingCam ? existingCam.fallback_max_age_sec : 86400 });

    const pxThreshInput = el('input', { type: 'number', min: 0, max: 255, value: existingCam ? existingCam.motion_pixel_threshold : 25 });
    const zonePctInput = el('input', { type: 'number', min: 0, max: 100, step: 0.1, value: existingCam ? existingCam.motion_zone_percent : 1.0 });
    const startDelayInput = el('input', { type: 'number', min: 0, value: existingCam ? existingCam.motion_start_delay_ms : 500 });
    const stopQuietInput = el('input', { type: 'number', min: 0, value: existingCam ? existingCam.motion_stop_quiet_ms : 5000 });
    const preTrigInput = el('input', { type: 'number', min: 0, value: existingCam ? existingCam.pre_trigger_sec : 5 });
    const postTrigInput = el('input', { type: 'number', min: 0, value: existingCam ? existingCam.post_trigger_sec : 10 });
    const bufSpanInput = el('input', { type: 'number', min: 0, value: existingCam ? existingCam.buffer_span_sec : 15 });
    const bufBytesInput = el('input', { type: 'number', min: 0, value: existingCam ? existingCam.buffer_bytes : 67108864 });

    function makeStreamSection(role, existingStream, optional) {
      const urlInput = el('input', {
        type: 'text',
        value: existingStream ? (existingStream.rtsp_url || '') : '',
        placeholder: 'rtsp://192.168.1.50:554/stream1',
        required: !optional,
      });
      const userInput = el('input', {
        type: 'text',
        value: existingStream ? (existingStream.username || '') : '',
        autocomplete: 'off',
      });
      const hasExistingPass = !!(existingStream && existingStream.has_password);
      const passInput = el('input', {
        type: 'password',
        value: '',
        autocomplete: 'new-password',
        placeholder: isEdit && hasExistingPass ? 'Leave blank to keep existing password' : 'Password (optional)',
      });
      const clearPassCheck = (isEdit && hasExistingPass)
        ? el('input', { type: 'checkbox', checked: false })
        : null;
      if (clearPassCheck) {
        passInput.addEventListener('input', () => {
          if (passInput.value !== '') {
            clearPassCheck.checked = false;
          }
        });
        clearPassCheck.addEventListener('change', () => {
          if (clearPassCheck.checked) {
            passInput.value = '';
          }
        });
      }
      const transportSelect = el('select', {},
        el('option', { value: 'tcp', text: 'tcp' }),
        el('option', { value: 'udp', text: 'udp' }),
      );
      transportSelect.value = (existingStream && existingStream.transport) || 'tcp';

      const testResultBox = el('div', { style: 'display:none' });
      const testBtn = el('button', {
        type: 'button',
        text: 'Test connection',
        onclick: async () => {
          testBtn.disabled = true;
          testResultBox.style.display = '';
          testResultBox.className = 'alert';
          testResultBox.textContent = 'Testing RTSP connection (up to 10s)...';
          try {
            const testURL = buildTestRTSPURL(urlInput.value, userInput.value.trim(), passInput.value);
            const res = await apiFetch('/api/v1/cameras/test', {
              method: 'POST',
              body: {
                rtsp_url: testURL,
                transport: transportSelect.value,
              },
            });
            const parts = [
              `Codec: ${(res.codec || 'unknown').toUpperCase()}`,
              res.width && res.height ? `${res.width}x${res.height}` : 'resolution unknown',
              `Audio: ${res.audio_codec || 'none'}`,
              `B-frames: ${res.has_b_frames ? 'yes (live view unsupported)' : 'no'}`,
            ];
            if (Array.isArray(res.warnings) && res.warnings.length > 0) {
              parts.push(`Warnings: ${res.warnings.join('; ')}`);
            }
            testResultBox.className = res.has_b_frames ? 'alert warn' : 'alert ok';
            testResultBox.textContent = parts.join(' | ');
          } catch (err) {
            testResultBox.className = 'alert error';
            testResultBox.textContent = err.message;
          } finally {
            testBtn.disabled = false;
          }
        },
      });

      const body = el('div', { className: 'form-grid' },
        el('div', { className: 'field' }, el('label', { text: 'RTSP URL' }), urlInput),
        el('div', { className: 'form-row' },
          el('div', { className: 'field' }, el('label', { text: 'Username' }), userInput),
          el('div', { className: 'field' }, el('label', { text: 'Password' }), passInput),
          el('div', { className: 'field' }, el('label', { text: 'Transport' }), transportSelect),
        ),
        clearPassCheck
          ? el('label', { className: 'field inline' }, clearPassCheck, el('span', { text: 'Clear stored password' }))
          : null,
        el('div', { className: 'action-row' }, testBtn),
        testResultBox,
      );

      return {
        body,
        setRequired(required) {
          urlInput.required = !optional || Boolean(required);
        },
        toInput() {
          const out = {
            role,
            rtsp_url: urlInput.value.trim(),
            username: userInput.value.trim(),
            transport: transportSelect.value,
          };
          if (clearPassCheck && clearPassCheck.checked) {
            out.password = '';
          } else if (passInput.value !== '') {
            out.password = passInput.value;
          } else if (!isEdit) {
            out.password = '';
          } else {
            out.password = null;
          }
          return out;
        },
      };
    }

    const mainSection = makeStreamSection('main', mainExisting, false);
    const subEnabledCheck = el('input', { type: 'checkbox', checked: !!subExisting });
    const subSection = makeStreamSection('sub', subExisting, true);
    const syncSubStream = () => {
      subSection.body.style.display = subEnabledCheck.checked ? '' : 'none';
      subSection.setRequired(subEnabledCheck.checked);
    };
    syncSubStream();
    subEnabledCheck.addEventListener('change', syncSubStream);

    const backdrop = el('div', { className: 'modal-backdrop' });
    const closeModal = () => {
      activeModalClosers.delete(closeModal);
      if (backdrop.parentNode) backdrop.parentNode.removeChild(backdrop);
    };
    activeModalClosers.add(closeModal);

    const saveBtn = el('button', { type: 'submit', className: 'primary', text: isEdit ? 'Save Changes' : 'Add Camera' });
    const form = el('form', {
      className: 'form-grid',
      onsubmit: async (e) => {
        e.preventDefault();
        setFormErr('');
        saveBtn.disabled = true;

        const streams = [mainSection.toInput()];
        if (subEnabledCheck.checked) {
          streams.push(subSection.toInput());
        }

        const payload = {
          name: nameInput.value.trim(),
          enabled: enabledInput.checked,
          record_mode: recordModeSelect.value,
          retention_max_age_sec: Number(retAgeInput.value),
          retention_max_bytes: Number(retBytesInput.value),
          fallback_mode: fallbackModeSelect.value,
          fallback_max_age_sec: Number(fallbackAgeInput.value),
          motion_mode: motionModeSelect.value,
          motion_pixel_threshold: Number(pxThreshInput.value),
          motion_zone_percent: Number(zonePctInput.value),
          motion_start_delay_ms: Number(startDelayInput.value),
          motion_stop_quiet_ms: Number(stopQuietInput.value),
          pre_trigger_sec: Number(preTrigInput.value),
          post_trigger_sec: Number(postTrigInput.value),
          buffer_span_sec: Number(bufSpanInput.value),
          buffer_bytes: Number(bufBytesInput.value),
          streams,
        };
        if (!isEdit) {
          payload.id = idInput.value.trim();
        }

        try {
          if (isEdit) {
            await apiFetch(`/api/v1/cameras/${encodeURIComponent(existingCam.id)}`, {
              method: 'PUT',
              body: payload,
            });
          } else {
            await apiFetch('/api/v1/cameras', {
              method: 'POST',
              body: payload,
            });
          }
          closeModal();
          showToast(isEdit ? 'Camera updated.' : 'Camera added.', 'ok');
          await loadCameras();
        } catch (err) {
          setFormErr(err.message);
        } finally {
          saveBtn.disabled = false;
        }
      },
    },
      formErr,
      el('div', { className: 'form-row' },
        el('div', { className: 'field' }, el('label', { text: 'Camera ID' }), idInput),
        el('div', { className: 'field' }, el('label', { text: 'Display Name' }), nameInput),
      ),
      el('label', { className: 'field inline' }, enabledInput, el('span', { text: 'Enabled' })),
      el('div', { className: 'section-title', text: 'Main Stream' }),
      mainSection.body,
      el('div', { className: 'section-title', text: 'Optional Sub Stream' }),
      el('label', { className: 'field inline' }, subEnabledCheck, el('span', { text: 'Use sub stream for motion decode' })),
      subSection.body,
      el('div', { className: 'section-title', text: 'Recording & Retention' }),
      el('div', { className: 'form-row' },
        el('div', { className: 'field' }, el('label', { text: 'Record Mode' }), recordModeSelect),
        el('div', { className: 'field' }, el('label', { text: 'Retention Max Age (sec, 0 = none)' }), retAgeInput),
        el('div', { className: 'field' }, el('label', { text: 'Retention Max Bytes (0 = none)' }), retBytesInput),
      ),
      el('div', { className: 'form-row' },
        el('div', { className: 'field' }, el('label', { text: 'Fallback Mode' }), fallbackModeSelect),
        el('div', { className: 'field' }, el('label', { text: 'Fallback Max Age (sec)' }), fallbackAgeInput),
      ),
      el('div', { className: 'section-title', text: 'Motion & Ring Buffer' }),
      el('div', { className: 'form-row' },
        el('div', { className: 'field' }, el('label', { text: 'Motion Mode' }), motionModeSelect),
        el('div', { className: 'field' }, el('label', { text: 'Pixel Threshold' }), pxThreshInput),
        el('div', { className: 'field' }, el('label', { text: 'Zone Percent (%)' }), zonePctInput),
      ),
      el('div', { className: 'form-row' },
        el('div', { className: 'field' }, el('label', { text: 'Start Delay (ms)' }), startDelayInput),
        el('div', { className: 'field' }, el('label', { text: 'Stop Quiet (ms)' }), stopQuietInput),
        el('div', { className: 'field' }, el('label', { text: 'Pre-Trigger (sec)' }), preTrigInput),
        el('div', { className: 'field' }, el('label', { text: 'Post-Trigger (sec)' }), postTrigInput),
      ),
      el('div', { className: 'form-row' },
        el('div', { className: 'field' }, el('label', { text: 'Buffer Span (sec)' }), bufSpanInput),
        el('div', { className: 'field' }, el('label', { text: 'Buffer Bytes' }), bufBytesInput),
      ),
      el('div', { className: 'action-row', style: 'justify-content:flex-end;margin-top:8px;' },
        el('button', { type: 'button', text: 'Cancel', onclick: closeModal }),
        saveBtn,
      ),
    );

    backdrop.appendChild(el('div', { className: 'modal' },
      el('div', { className: 'modal-header' },
        el('h2', { text: isEdit ? `Edit Camera: ${existingCam.id}` : 'Add Camera' }),
        el('button', { type: 'button', className: 'small', text: 'Close', onclick: closeModal }),
      ),
      form,
    ));
    document.body.appendChild(backdrop);
  }

  function openRemoveModal(cam) {
    const backdrop = el('div', { className: 'modal-backdrop' });
    const closeModal = () => {
      activeModalClosers.delete(closeModal);
      if (backdrop.parentNode) backdrop.parentNode.removeChild(backdrop);
    };
    activeModalClosers.add(closeModal);
    const errEl = el('div', { className: 'alert error', style: 'display:none' });

    const closeBtn = el('button', { type: 'button', className: 'small', text: 'Close', onclick: closeModal });
    const cancelBtn = el('button', { type: 'button', text: 'Cancel', onclick: closeModal });
    const keepBtn = el('button', { type: 'button', text: 'Keep recordings', onclick: () => doDelete(false) });
    const deleteBtn = el('button', { type: 'button', className: 'danger', text: 'Delete recordings now', onclick: () => doDelete(true) });

    const setBusy = (busy) => {
      keepBtn.disabled = busy;
      deleteBtn.disabled = busy;
      cancelBtn.disabled = busy;
      closeBtn.disabled = busy;
    };

    const doDelete = async (deleteRecordings) => {
      errEl.style.display = 'none';
      setBusy(true);
      try {
        await apiFetch(
          `/api/v1/cameras/${encodeURIComponent(cam.id)}?delete_recordings=${deleteRecordings ? 'true' : 'false'}`,
          { method: 'DELETE' },
        );
        closeModal();
        showToast(deleteRecordings ? 'Camera and recordings deleted.' : 'Camera removed (recordings kept).', 'ok');
        await loadCameras();
      } catch (err) {
        errEl.style.display = '';
        errEl.textContent = err.message;
      } finally {
        setBusy(false);
      }
    };

    backdrop.appendChild(el('div', { className: 'modal', style: 'max-width:480px;' },
      el('div', { className: 'modal-header' },
        el('h2', { text: `Remove Camera: ${cam.name || cam.id}` }),
        closeBtn,
      ),
      errEl,
      el('p', { text: 'Choose whether to keep existing recordings on disk (soft-remove) or permanently delete all recordings and events for this camera.' }),
      el('div', { className: 'action-row', style: 'justify-content:flex-end;margin-top:16px;' },
        cancelBtn,
        keepBtn,
        deleteBtn,
      ),
    ));
    document.body.appendChild(backdrop);
  }

  function render() {
    if (disposed) return;
    cardRefs.clear();
    clearEl(container);

    container.appendChild(el('div', { className: 'page-header' },
      el('h1', { text: 'Cameras' }),
      el('div', { className: 'action-row' },
        el('button', { type: 'button', text: 'Refresh', onclick: loadCameras }),
        el('button', { type: 'button', className: 'primary', text: 'Add Camera', onclick: () => openCameraModal(null) }),
      ),
    ));

    const activeCams = cameras.filter((c) => !c.removed);
    const removedCams = cameras.filter((c) => c.removed);

    if (activeCams.length === 0) {
      container.appendChild(el('div', { className: 'card', style: 'margin-bottom:16px;' },
        el('p', { className: 'muted', text: 'No active cameras configured.' }),
      ));
    } else {
      const list = el('div', { className: 'camera-cards', style: 'margin-bottom:20px;' });
      for (const cam of activeCams) {
        const connBadge = el('span', { className: 'badge' });
        const recVal = el('span', { className: 'stat-v' });
        const motionVal = el('span', { className: 'stat-v' });
        const mediaVal = el('span', { className: 'stat-v mono' });
        const countersVal = el('span', { className: 'stat-v mono' });
        const alertsBox = el('div', {});

        const streamSummary = (cam.streams || []).map((s) => `${s.role}: ${s.rtsp_url} (${s.transport})`).join(' | ');

        const card = el('div', { className: 'card camera-card' },
          el('div', { className: 'camera-card-top' },
            el('div', {},
              el('div', { className: 'action-row', style: 'align-items:center;' },
                el('strong', { style: 'font-size:16px;', text: cam.name || cam.id }),
                el('span', { className: 'mono muted', text: `(${cam.id})` }),
                connBadge,
                el('span', { className: `badge ${cam.enabled ? 'accent' : ''}`, text: cam.enabled ? 'Enabled' : 'Disabled' }),
                el('span', { className: 'badge', text: `Record: ${cam.record_mode}` }),
                el('span', { className: 'badge', text: `Motion: ${cam.motion_mode}` }),
              ),
              el('div', { className: 'mono muted', style: 'margin-top:4px;', text: streamSummary }),
            ),
            el('div', { className: 'action-row' },
              el('button', { type: 'button', className: 'small', text: 'View / Timeline', onclick: () => appCtx.navigate(`/cameras/${encodeURIComponent(cam.id)}`) }),
              el('button', { type: 'button', className: 'small', text: 'Zones', onclick: () => appCtx.navigate(`/zones/${encodeURIComponent(cam.id)}`) }),
              el('button', { type: 'button', className: 'small', text: 'Edit', onclick: () => openCameraModal(cam) }),
              el('button', { type: 'button', className: 'small danger', text: 'Remove', onclick: () => openRemoveModal(cam) }),
            ),
          ),
          el('div', { className: 'camera-stats' },
            el('div', {}, el('span', { className: 'stat-k', text: 'Stream' }), mediaVal),
            el('div', {}, el('span', { className: 'stat-k', text: 'Recording State' }), recVal),
            el('div', {}, el('span', { className: 'stat-k', text: 'Motion State' }), motionVal),
            el('div', {}, el('span', { className: 'stat-k', text: 'Counters' }), countersVal),
          ),
          alertsBox,
        );

        const initialStatus = (!cam.enabled || cam.removed) ? null : (getCameraStatus(cam.id) || cam.status);
        cardRefs.set(cam.id, { cam, connBadge, recVal, motionVal, mediaVal, countersVal, alertsBox });
        updateCardStatus(cam.id, initialStatus);
        list.appendChild(card);
      }
      container.appendChild(list);
    }

    if (removedCams.length > 0) {
      const removedList = el('div', { className: 'camera-cards' });
      for (const cam of removedCams) {
        removedList.appendChild(el('div', { className: 'card camera-card' },
          el('div', { className: 'camera-card-top' },
            el('div', { className: 'action-row', style: 'align-items:center;' },
              el('strong', { text: cam.name || cam.id }),
              el('span', { className: 'mono muted', text: `(${cam.id})` }),
              el('span', { className: 'badge warn', text: 'Removed' }),
              el('span', { className: 'muted', text: `Updated ${formatTimeLocal(cam.updated_at)}` }),
            ),
            el('button', {
              type: 'button',
              className: 'small primary',
              text: 'Open Recordings Timeline',
              onclick: () => appCtx.navigate(`/cameras/${encodeURIComponent(cam.id)}`),
            }),
          ),
        ));
      }
      container.appendChild(el('div', {},
        el('h2', { style: 'font-size:17px;margin-bottom:10px;', text: 'Removed Cameras (Recordings Kept)' }),
        removedList,
      ));
    }
  }

  async function loadCameras() {
    const myLoadSeq = ++loadSeq;
    clearEl(container);
    container.appendChild(el('div', { className: 'muted', text: 'Loading cameras...' }));
    try {
      const fetched = await apiFetch('/api/v1/cameras?include_removed=true');
      if (disposed || myLoadSeq !== loadSeq) return;
      cameras = fetched;
      render();
    } catch (err) {
      if (!disposed && myLoadSeq === loadSeq) {
        clearEl(container);
        container.appendChild(el('div', { className: 'alert error', text: err.message }));
      }
    }
  }

  const unsub = subscribeStatus((ev) => {
    if (disposed) return;
    if (ev.type === 'camera_status' && ev.camera_id) {
      updateCardStatus(ev.camera_id, ev.status);
    } else if ((ev.type === 'status' || ev.type === 'system_status') && ev.cameras) {
      for (const id of cardRefs.keys()) {
        updateCardStatus(id, ev.cameras[id] || null);
      }
    }
  });

  const cleanup = () => {
    disposed = true;
    unsub();
  };
  if (appCtx && typeof appCtx.onDispose === 'function') {
    appCtx.onDispose(cleanup);
  }

  await loadCameras();

  return cleanup;
}

// =========================================================================
// System View
// =========================================================================

async function mountSystemView(container, appCtx) {
  let disposed = false;
  let sysData = null;
  let loadSeq = 0;
  let statusRefs = null;
  let formRefs = null;

  function updateStatusCards() {
    if (disposed || !sysData || !statusRefs) return;

    const { storage, ffmpeg } = statusRefs;
    storage.badge.className = `badge ${sysData.storage_available ? 'ok' : 'danger'}`;
    storage.badge.textContent = sysData.storage_available ? 'Available' : 'Unavailable';

    clearEl(storage.alertsBox);
    if (sysData.storage_error) {
      storage.alertsBox.appendChild(el('div', { className: 'alert error', text: sysData.storage_error }));
    }
    if (sysData.floor_paused) {
      storage.alertsBox.appendChild(el('div', { className: 'alert warn', text: 'Free-space floor reached: continuous fallback paused.' }));
    }

    storage.dirVal.textContent = sysData.storage_dir || '(not configured)';
    storage.usedVal.textContent = formatBytes(sysData.total_segment_bytes);
    storage.freeVal.textContent = sysData.free_bytes !== null && sysData.free_bytes !== undefined
      ? formatBytes(sysData.free_bytes)
      : 'Unknown';
    storage.floorVal.textContent = formatBytes(sysData.min_free_bytes);
    storage.unfinVal.textContent = String(sysData.unfinalised_count);
    storage.dmgVal.textContent = String(sysData.damaged_count);
    storage.mismatchVal.textContent = String(sysData.keyframe_mismatches);

    const dec = (sysData.ffmpeg_info && sysData.ffmpeg_info.decoders) || {};
    ffmpeg.badge.className = `badge ${sysData.ffmpeg_available ? 'ok' : 'warn'}`;
    ffmpeg.badge.textContent = sysData.ffmpeg_available ? 'Available' : 'Unavailable';

    clearEl(ffmpeg.alertsBox);
    if (sysData.ffmpeg_error) {
      ffmpeg.alertsBox.appendChild(el('div', { className: 'alert warn', text: sysData.ffmpeg_error }));
    }
    if (sysData.ffmpeg_install_hint) {
      ffmpeg.alertsBox.appendChild(el('div', { className: 'alert', text: sysData.ffmpeg_install_hint }));
    }

    ffmpeg.wardreelVerVal.textContent = sysData.version || 'dev';
    ffmpeg.ffmpegVerVal.textContent = (sysData.ffmpeg_info && sysData.ffmpeg_info.version) || 'n/a';
    ffmpeg.h264Val.textContent = dec.h264 ? 'Yes' : 'No';
    ffmpeg.h265Val.textContent = dec.h265 ? 'Yes' : 'No';

    const { logging } = statusRefs;
    logging.levelSel.value = sysData.log_level || 'info';
    logging.levelSel.disabled = !sysData.log_level;
    logging.fileVal.textContent = sysData.log_file || '(disabled)';
    clearEl(logging.alertsBox);
    if (sysData.log_file_error) {
      logging.alertsBox.appendChild(el('div', { className: 'alert error', text: `Log file: ${sysData.log_file_error}` }));
    }
  }

  function populateSettingsForm() {
    if (disposed || !sysData || !formRefs) return;
    formRefs.storageDirInput.value = sysData.storage_dir || '';
    formRefs.minFreeInput.value = sysData.min_free_bytes;
    formRefs.segLenInput.value = sysData.segment_len_sec;
    formRefs.slotBytesInput.value = sysData.slot_bytes;
  }

  function renderShell() {
    if (disposed || !sysData) return;
    clearEl(container);

    const kvRow = (k) => {
      const valEl = el('span', { className: 'mono' });
      const row = el('div', { className: 'kv-item' },
        el('span', { className: 'muted', text: k }),
        valEl,
      );
      return { row, valEl };
    };

    const storageBadge = el('span', { className: 'badge' });
    const storageAlertsBox = el('div', {});
    const dirRow = kvRow('Directory');
    const usedRow = kvRow('Used by Segments');
    const freeRow = kvRow('Free Space');
    const floorRow = kvRow('Min Free Floor');
    const unfinRow = kvRow('Unfinalised Segments');
    const dmgRow = kvRow('Damaged Segments');
    const mismatchRow = kvRow('Keyframe Mismatches');

    const storageCard = el('div', { className: 'card' },
      el('div', { className: 'page-header', style: 'margin-bottom:10px;' },
        el('h3', { style: 'margin:0', text: 'Storage' }),
        storageBadge,
      ),
      storageAlertsBox,
      el('div', { className: 'kv-list' },
        dirRow.row,
        usedRow.row,
        freeRow.row,
        floorRow.row,
        unfinRow.row,
        dmgRow.row,
        mismatchRow.row,
      ),
    );

    const ffmpegBadge = el('span', { className: 'badge' });
    const ffmpegAlertsBox = el('div', {});
    const wardreelVerRow = kvRow('wardreel Version');
    const ffmpegVerRow = kvRow('FFmpeg Version');
    const h264Row = kvRow('H.264 Decoder');
    const h265Row = kvRow('H.265 Decoder');

    const ffmpegCard = el('div', { className: 'card' },
      el('div', { className: 'page-header', style: 'margin-bottom:10px;' },
        el('h3', { style: 'margin:0', text: 'FFmpeg & Build' }),
        ffmpegBadge,
      ),
      ffmpegAlertsBox,
      el('div', { className: 'kv-list' },
        wardreelVerRow.row,
        ffmpegVerRow.row,
        h264Row.row,
        h265Row.row,
      ),
    );

    const logLevelSel = el('select', {},
      ...['debug', 'info', 'warn', 'error'].map((l) => el('option', { value: l, text: l })));
    logLevelSel.addEventListener('change', async () => {
      logLevelSel.disabled = true;
      try {
        sysData = await apiFetch('/api/v1/system/settings', {
          method: 'PUT',
          body: { log_level: logLevelSel.value },
        });
        showToast(`Log level set to ${sysData.log_level}.`, 'ok');
      } catch (err) {
        showToast(err.message, 'error');
      } finally {
        updateStatusCards();
      }
    });
    const logFileRow = kvRow('Log File');
    const loggingAlertsBox = el('div', {});
    const loggingCard = el('div', { className: 'card' },
      el('div', { className: 'page-header', style: 'margin-bottom:10px;' },
        el('h3', { style: 'margin:0', text: 'Logging' }),
        el('a', {
          href: '/logs',
          text: 'View logs',
          onclick: (e) => {
            e.preventDefault();
            appCtx.navigate('/logs');
          },
        }),
      ),
      loggingAlertsBox,
      el('div', { className: 'kv-list' },
        el('div', { className: 'kv-item' }, el('span', { className: 'muted', text: 'Log Level' }), logLevelSel),
        logFileRow.row,
      ),
    );

    statusRefs = {
      logging: {
        levelSel: logLevelSel,
        fileVal: logFileRow.valEl,
        alertsBox: loggingAlertsBox,
      },
      storage: {
        badge: storageBadge,
        alertsBox: storageAlertsBox,
        dirVal: dirRow.valEl,
        usedVal: usedRow.valEl,
        freeVal: freeRow.valEl,
        floorVal: floorRow.valEl,
        unfinVal: unfinRow.valEl,
        dmgVal: dmgRow.valEl,
        mismatchVal: mismatchRow.valEl,
      },
      ffmpeg: {
        badge: ffmpegBadge,
        alertsBox: ffmpegAlertsBox,
        wardreelVerVal: wardreelVerRow.valEl,
        ffmpegVerVal: ffmpegVerRow.valEl,
        h264Val: h264Row.valEl,
        h265Val: h265Row.valEl,
      },
    };

    const storageDirInput = el('input', { type: 'text' });
    const minFreeInput = el('input', { type: 'number', min: 0 });
    const segLenInput = el('input', { type: 'number', min: 10, max: 3600 });
    const slotBytesInput = el('input', { type: 'number', min: 0 });
    const formErr = el('div', { className: 'alert error', style: 'display:none' });
    const saveBtn = el('button', { type: 'submit', className: 'primary', text: 'Save Settings' });

    formRefs = {
      storageDirInput,
      minFreeInput,
      segLenInput,
      slotBytesInput,
      formErr,
    };

    const settingsForm = el('form', {
      className: 'form-grid',
      onsubmit: async (e) => {
        e.preventDefault();
        formErr.style.display = 'none';
        saveBtn.disabled = true;
        try {
          const payload = {
            min_free_bytes: Number(minFreeInput.value),
            segment_len_sec: Number(segLenInput.value),
            slot_bytes: Number(slotBytesInput.value),
          };
          if (storageDirInput.value.trim() !== '') {
            payload.storage_dir = storageDirInput.value.trim();
          }
          sysData = await apiFetch('/api/v1/system/settings', {
            method: 'PUT',
            body: payload,
          });
          showToast('System settings saved.', 'ok');
          updateStatusCards();
          populateSettingsForm();
        } catch (err) {
          formErr.style.display = '';
          formErr.textContent = err.message;
        } finally {
          saveBtn.disabled = false;
        }
      },
    },
      formErr,
      el('div', { className: 'field' }, el('label', { text: 'Storage Directory' }), storageDirInput),
      el('div', { className: 'form-row' },
        el('div', { className: 'field' }, el('label', { text: 'Min Free Space Floor (bytes)' }), minFreeInput),
        el('div', { className: 'field' }, el('label', { text: 'Segment Length (sec, 10–3600)' }), segLenInput),
        el('div', { className: 'field' }, el('label', { text: 'Slot Size (bytes, 0 = auto, or 65536–16777216)' }), slotBytesInput),
      ),
      el('div', { className: 'action-row' }, saveBtn),
    );

    container.appendChild(el('div', { className: 'page-header' },
      el('h1', { text: 'System' }),
      el('button', { type: 'button', text: 'Refresh', onclick: load }),
    ));
    container.appendChild(el('div', { className: 'sys-grid' }, storageCard, ffmpegCard, loggingCard));
    container.appendChild(el('div', { className: 'card' },
      el('h3', { style: 'margin-top:0', text: 'Storage & Segment Settings' }),
      settingsForm,
    ));

    updateStatusCards();
    populateSettingsForm();
  }

  async function load() {
    const myLoadSeq = ++loadSeq;
    statusRefs = null;
    formRefs = null;
    clearEl(container);
    container.appendChild(el('div', { className: 'muted', text: 'Loading system status...' }));
    try {
      const fetched = await apiFetch('/api/v1/system');
      if (disposed || myLoadSeq !== loadSeq) return;
      sysData = fetched;
      renderShell();
    } catch (err) {
      if (!disposed && myLoadSeq === loadSeq) {
        clearEl(container);
        container.appendChild(el('div', { className: 'alert error', text: err.message }));
      }
    }
  }

  const unsub = subscribeStatus((ev) => {
    if (disposed || !sysData || !ev.system) return;
    if (ev.type === 'system_status' || ev.type === 'status') {
      sysData = {
        ...sysData,
        storage_available: ev.system.storage_available,
        storage_error: ev.system.storage_error,
        unfinalised_count: ev.system.unfinalised_count,
        damaged_count: ev.system.damaged_count,
        keyframe_mismatches: ev.system.keyframe_mismatches,
        floor_paused: ev.system.floor_paused,
        ffmpeg_available: ev.system.ffmpeg_available,
        ffmpeg_error: ev.system.ffmpeg_error,
      };
      updateStatusCards();
    }
  });

  const cleanup = () => {
    disposed = true;
    unsub();
  };
  if (appCtx && typeof appCtx.onDispose === 'function') {
    appCtx.onDispose(cleanup);
  }

  await load();

  return cleanup;
}

// =========================================================================
// Bootstrap
// =========================================================================

window.addEventListener('popstate', () => {
  if (authState.authenticated) {
    renderRoute();
  }
});

window.addEventListener('beforeunload', () => {
  closeSSE();
  teardownActiveView();
});

async function bootstrap() {
  try {
    authState = await apiFetch('/api/v1/auth/status', { skipAuthRedirect: true });
    if (authState.authenticated) {
      startAuthenticatedShell();
    } else {
      renderAuthView();
    }
  } catch (err) {
    clearEl(rootEl);
    rootEl.appendChild(el('div', { className: 'auth-wrap' },
      el('div', { className: 'card' },
        el('div', { className: 'alert error', text: `Failed to contact wardreel server: ${err.message}` }),
        el('button', { type: 'button', className: 'primary', text: 'Retry', onclick: bootstrap }),
      ),
    ));
  }
}

bootstrap();
