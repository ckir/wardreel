import { createLiveSession } from '/live.js';

const DAY_MS = 24 * 60 * 60 * 1000;

function todayInputValue() {
  const now = new Date();
  const y = now.getFullYear();
  const m = String(now.getMonth() + 1).padStart(2, '0');
  const d = String(now.getDate()).padStart(2, '0');
  return `${y}-${m}-${d}`;
}

function dayRangeFromInput(dateStr) {
  const parts = String(dateStr || '').split('-').map(Number);
  let d = null;
  if (parts.length === 3 && parts.every((n) => Number.isFinite(n))) {
    const [y, m, day] = parts;
    const candidate = new Date(y, m - 1, day, 0, 0, 0, 0);
    if (!Number.isNaN(candidate.getTime())) {
      const endCandidate = new Date(candidate.getTime() + DAY_MS);
      if (!Number.isNaN(endCandidate.getTime())) {
        d = candidate;
      }
    }
  }
  if (!d || Number.isNaN(d.getTime())) {
    const now = new Date();
    d = new Date(now.getFullYear(), now.getMonth(), now.getDate(), 0, 0, 0, 0);
  }
  const fromMs = d.getTime();
  const toMs = fromMs + DAY_MS;
  return {
    fromMs,
    toMs,
    fromISO: d.toISOString(),
    toISO: new Date(toMs).toISOString(),
  };
}

function formatDurationMs(ms) {
  if (ms === null || ms === undefined) return 'Unknown';
  const totalSec = Math.max(0, Math.round(ms / 1000));
  const m = Math.floor(totalSec / 60);
  const s = totalSec % 60;
  return m > 0 ? `${m}m ${s}s` : `${s}s`;
}

function isPlayableSegment(seg) {
  return seg && seg.state !== 'damaged';
}

export async function mountCameraView(container, ctx, cameraId) {
  const { el, clearEl } = ctx;
  let disposed = false;
  let liveSession = null;
  let muted = true;
  let camera = null;
  let timelineData = { segments: [], events: [] };
  let currentRange = dayRangeFromInput(todayInputValue());
  let currentSegmentId = null;
  let playSeq = 0;
  let timelineSeq = 0;
  let unsub = null;
  let playbackVideo = null;
  let playbackStatusEl = null;
  let timelineAreaEl = null;
  let statusBadgeEl = null;
  let statusMetaEl = null;

  const cleanup = () => {
    disposed = true;
    if (unsub) {
      unsub();
      unsub = null;
    }
    if (liveSession) {
      liveSession.close();
      liveSession = null;
    }
    if (playbackVideo) {
      const video = playbackVideo;
      playbackVideo = null;
      try {
        video.pause();
      } catch (_) {}
      video.removeAttribute('src');
      video.load();
    }
  };
  if (typeof ctx.onDispose === 'function') {
    ctx.onDispose(cleanup);
  }

  function setPlaybackStatus(kind, msg) {
    if (!playbackStatusEl) return;
    if (!msg) {
      playbackStatusEl.className = 'alert hidden';
      playbackStatusEl.style.display = 'none';
      playbackStatusEl.textContent = '';
      return;
    }
    playbackStatusEl.style.display = '';
    playbackStatusEl.className = `alert ${kind}`;
    playbackStatusEl.textContent = msg;
  }

  function updateHeaderStatus(st) {
    if (!statusBadgeEl || !statusMetaEl) return;
    if (camera && camera.removed) {
      statusBadgeEl.className = 'badge warn';
      statusBadgeEl.textContent = 'Removed — recordings only';
      statusMetaEl.textContent = 'Soft-removed camera. Historical recordings remain playable.';
      return;
    }
    if (camera && !camera.enabled) {
      statusBadgeEl.className = 'badge';
      statusBadgeEl.textContent = 'Disabled';
      statusMetaEl.textContent = 'Camera is disabled; live view paused.';
      return;
    }
    const connected = !!(st && st.connected);
    statusBadgeEl.className = `badge ${connected ? 'ok' : 'danger'}`;
    statusBadgeEl.textContent = connected ? 'Connected' : 'Offline';

    const parts = [];
    if (st && st.codec) parts.push(st.codec.toUpperCase());
    if (st && st.width && st.height) parts.push(`${st.width}x${st.height}`);
    if (st && st.bitrate_bps) parts.push(ctx.formatBitrate(st.bitrate_bps));
    if (st && st.recording_state) parts.push(`Rec: ${st.recording_state}`);
    if (st && st.motion_state) parts.push(`Motion: ${st.motion_state}`);
    statusMetaEl.textContent = parts.join(' | ') || 'No live status yet';
  }

  async function inspectSegmentFailure(segId, fallbackStatus, expectedPlaySeq) {
    const myPlaySeq = expectedPlaySeq !== undefined ? expectedPlaySeq : ++playSeq;
    try {
      const res = await fetch(`/api/v1/segments/${segId}`, {
        method: 'GET',
        credentials: 'same-origin',
        headers: {
          Range: 'bytes=0-0',
        },
      });
      if (disposed || currentSegmentId !== segId || playSeq !== myPlaySeq) return;
      if (res.status === 401) {
        ctx.onUnauthorized();
        return;
      }
      if (res.ok) {
        if (res.body && typeof res.body.cancel === 'function') {
          res.body.cancel().catch(() => {});
        }
        setPlaybackStatus(
          'error',
          `Segment #${segId} failed to decode in browser (media codec may be unsupported; HTTP ${res.status}).`,
        );
        return;
      }
      const retryAfter = res.headers.get('Retry-After');
      let msg = `Segment #${segId} unavailable (${res.status})`;
      try {
        const body = await res.json();
        if (disposed || currentSegmentId !== segId || playSeq !== myPlaySeq) return;
        if (body && body.error) {
          msg = `HTTP ${res.status}: ${body.error}`;
        }
      } catch {
        // Ignore non-JSON error bodies.
      }
      if (disposed || currentSegmentId !== segId || playSeq !== myPlaySeq) return;
      if (retryAfter) {
        msg += ` (retry after ${retryAfter}s)`;
      }
      setPlaybackStatus('error', msg);
    } catch {
      if (!disposed && currentSegmentId === segId && playSeq === myPlaySeq) {
        setPlaybackStatus('error', `Failed to fetch segment #${segId}${fallbackStatus ? ` (${fallbackStatus})` : ''}.`);
      }
    }
  }

  async function playSegment(seg) {
    if (!seg || disposed || !playbackVideo) return;
    const segId = seg.id;
    const myPlaySeq = ++playSeq;
    currentSegmentId = segId;
    renderTimelineContent();
    setPlaybackStatus('ok', `Loading segment #${segId} (${ctx.formatTimeLocal(seg.start_utc)})...`);

    const url = `/api/v1/segments/${segId}`;
    try {
      const headRes = await fetch(url, {
        method: 'HEAD',
        credentials: 'same-origin',
      });
      if (disposed || currentSegmentId !== segId || playSeq !== myPlaySeq) return;
      if (headRes.status === 401) {
        ctx.onUnauthorized();
        return;
      }
      if (!headRes.ok) {
        await inspectSegmentFailure(segId, headRes.status, myPlaySeq);
        return;
      }

      if (disposed || currentSegmentId !== segId || playSeq !== myPlaySeq || !playbackVideo) return;
      playbackVideo.src = url;
      playbackVideo.load();
      setPlaybackStatus('ok', `Playing segment #${segId} — ${ctx.formatTimeLocal(seg.start_utc)} (${seg.state}${seg.fallback ? ', fallback' : ''})`);
      playbackVideo.play().catch(() => {});
    } catch {
      if (!disposed && currentSegmentId === segId && playSeq === myPlaySeq) {
        setPlaybackStatus('error', `Network error loading segment #${segId}.`);
      }
    }
  }

  function playNextChronologicalSegment() {
    const segs = sortedSegments();
    const idx = segs.findIndex((s) => s.id === currentSegmentId);
    if (idx < 0) return;
    for (let i = idx + 1; i < segs.length; i++) {
      if (isPlayableSegment(segs[i])) {
        playSegment(segs[i]);
        return;
      }
    }
    setPlaybackStatus('ok', 'Reached end of playable recordings for this day.');
  }

  function sortedSegments() {
    return [...(timelineData.segments || [])].sort(
      (a, b) => Date.parse(a.start_utc) - Date.parse(b.start_utc),
    );
  }

  function findSegmentForEvent(ev) {
    const segs = sortedSegments();
    const evStart = Date.parse(ev.start_utc);
    const evEnd = ev.end_utc ? Date.parse(ev.end_utc) : evStart + 10000;

    for (const seg of segs) {
      if (!isPlayableSegment(seg)) continue;
      const segStart = Date.parse(seg.start_utc);
      const segEnd = seg.duration_ms ? segStart + seg.duration_ms : segStart + 60000;
      if (segEnd >= evStart && segStart <= evEnd) {
        return seg;
      }
    }
    let nearest = null;
    let bestDiff = Infinity;
    for (const seg of segs) {
      if (!isPlayableSegment(seg)) continue;
      const diff = Math.abs(Date.parse(seg.start_utc) - evStart);
      if (diff < bestDiff) {
        bestDiff = diff;
        nearest = seg;
      }
    }
    return nearest;
  }

  function renderTimelineContent() {
    if (!timelineAreaEl || disposed) return;
    clearEl(timelineAreaEl);

    const segs = sortedSegments();
    const events = [...(timelineData.events || [])].sort(
      (a, b) => Date.parse(a.start_utc) - Date.parse(b.start_utc),
    );
    const spanMs = Math.max(1, currentRange.toMs - currentRange.fromMs);

    const hoursRow = el('div', { className: 'timeline-hours' });
    for (let h = 0; h <= 24; h += 4) {
      hoursRow.appendChild(el('span', { text: `${String(h).padStart(2, '0')}:00` }));
    }

    const segTrack = el('div', { className: 'timeline-track' });
    for (const seg of segs) {
      const startMs = Date.parse(seg.start_utc);
      const durMs = seg.duration_ms && seg.duration_ms > 0 ? seg.duration_ms : 60000;
      const leftPct = Math.max(0, Math.min(100, ((startMs - currentRange.fromMs) / spanMs) * 100));
      const rightPct = Math.max(0, Math.min(100, ((startMs + durMs - currentRange.fromMs) / spanMs) * 100));
      const widthPct = Math.max(0.4, rightPct - leftPct);

      const classes = ['tl-seg', seg.state || 'closed'];
      if (seg.fallback) classes.push('fallback');
      if (seg.id === currentSegmentId) classes.push('selected');

      const block = el('div', {
        className: classes.join(' '),
        title: `#${seg.id} | ${ctx.formatTimeLocal(seg.start_utc)} | ${formatDurationMs(seg.duration_ms)} | ${seg.state}${seg.fallback ? ' (fallback)' : ''}`,
        onclick: () => playSegment(seg),
      });
      block.style.left = `${leftPct}%`;
      block.style.width = `${widthPct}%`;
      segTrack.appendChild(block);
    }

    const evTrack = el('div', { className: 'timeline-events-track' });
    for (const ev of events) {
      const startMs = Date.parse(ev.start_utc);
      const endMs = ev.end_utc ? Date.parse(ev.end_utc) : startMs + 10000;
      const leftPct = Math.max(0, Math.min(100, ((startMs - currentRange.fromMs) / spanMs) * 100));
      const rightPct = Math.max(0, Math.min(100, ((endMs - currentRange.fromMs) / spanMs) * 100));
      const widthPct = Math.max(0.5, rightPct - leftPct);

      const marker = el('div', {
        className: 'tl-event',
        title: `Motion (${ev.zone_name || 'full'}) | peak ${Number(ev.peak_score || 0).toFixed(2)}% | ${ctx.formatTimeLocal(ev.start_utc)}`,
        onclick: () => {
          const seg = findSegmentForEvent(ev);
          if (seg) {
            playSegment(seg);
          } else {
            setPlaybackStatus('warn', 'No playable segment covers that motion event.');
          }
        },
      });
      marker.style.left = `${leftPct}%`;
      marker.style.width = `${widthPct}%`;
      evTrack.appendChild(marker);
    }

    const barWrap = el('div', { className: 'timeline-bar-wrap' },
      hoursRow,
      segTrack,
      evTrack,
      el('div', {
        className: 'muted mono',
        style: 'margin-top: 6px;',
        text: `UTC window: ${currentRange.fromISO} -> ${currentRange.toISO} (${segs.length} segments, ${events.length} motion events)`,
      }),
    );

    const segListEl = el('div', { className: 'list-scroll' });
    if (segs.length === 0) {
      segListEl.appendChild(el('div', { className: 'muted', text: 'No recorded segments in this 24h window.' }));
    } else {
      for (const seg of segs) {
        const badges = [
          el('span', {
            className: `badge ${seg.state === 'damaged' ? 'danger' : (seg.state === 'unfinalised' ? 'warn' : 'accent')}`,
            text: seg.state,
          }),
        ];
        if (seg.fallback) {
          badges.push(el('span', { className: 'badge warn', text: 'fallback' }));
        }
        segListEl.appendChild(el('button', {
          type: 'button',
          className: `list-item${seg.id === currentSegmentId ? ' active' : ''}`,
          onclick: () => playSegment(seg),
        },
          el('div', {},
            el('div', { className: 'mono', text: `#${seg.id} ${ctx.formatTimeLocal(seg.start_utc)}` }),
            el('div', { className: 'muted', text: `${formatDurationMs(seg.duration_ms)} | ${ctx.formatBytes(seg.bytes)}` }),
          ),
          el('div', { className: 'action-row' }, ...badges),
        ));
      }
    }

    const evListEl = el('div', { className: 'list-scroll' });
    if (events.length === 0) {
      evListEl.appendChild(el('div', { className: 'muted', text: 'No motion events in this 24h window.' }));
    } else {
      for (const ev of events) {
        const endLabel = ev.end_utc ? ctx.formatTimeLocal(ev.end_utc) : 'ongoing';
        evListEl.appendChild(el('button', {
          type: 'button',
          className: 'list-item',
          onclick: () => {
            const seg = findSegmentForEvent(ev);
            if (seg) playSegment(seg);
            else setPlaybackStatus('warn', 'No playable segment covers that motion event.');
          },
        },
          el('div', {},
            el('div', { text: `Zone: ${ev.zone_name || 'full'}` }),
            el('div', { className: 'muted mono', text: `${ctx.formatTimeLocal(ev.start_utc)} -> ${endLabel}` }),
          ),
          el('span', { className: 'badge ok', text: `Peak ${Number(ev.peak_score || 0).toFixed(2)}%` }),
        ));
      }
    }

    const lists = el('div', { className: 'split-lists' },
      el('div', { className: 'card' },
        el('h3', { style: 'margin-top:0', text: 'Segments' }),
        segListEl,
      ),
      el('div', { className: 'card' },
        el('h3', { style: 'margin-top:0', text: 'Motion Events' }),
        evListEl,
      ),
    );

    timelineAreaEl.appendChild(barWrap);
    timelineAreaEl.appendChild(lists);
  }

  async function loadTimeline(dateStr) {
    const myTimelineSeq = ++timelineSeq;
    const range = dayRangeFromInput(dateStr);
    currentRange = range;
    if (timelineAreaEl) {
      clearEl(timelineAreaEl);
      timelineAreaEl.appendChild(el('div', { className: 'muted', text: 'Loading 24h timeline...' }));
    }
    try {
      const q = new URLSearchParams({
        from: range.fromISO,
        to: range.toISO,
      });
      const data = await ctx.apiFetch(
        `/api/v1/cameras/${encodeURIComponent(cameraId)}/timeline?${q.toString()}`,
      );
      if (disposed || myTimelineSeq !== timelineSeq) return;
      timelineData = data;
      currentRange = range;
      renderTimelineContent();
    } catch (err) {
      if (disposed || myTimelineSeq !== timelineSeq || !timelineAreaEl) return;
      clearEl(timelineAreaEl);
      timelineAreaEl.appendChild(el('div', { className: 'alert error', text: err.message }));
    }
  }

  function renderShell() {
    clearEl(container);
    statusBadgeEl = el('span', { className: 'badge' });
    statusMetaEl = el('span', { className: 'muted mono' });

    const headerButtons = [
      el('button', { type: 'button', text: 'Back to Cameras', onclick: () => ctx.navigate('/cameras') }),
    ];
    if (!camera.removed) {
      headerButtons.unshift(el('button', {
        type: 'button',
        text: 'Zone Editor',
        onclick: () => ctx.navigate(`/zones/${encodeURIComponent(camera.id)}`),
      }));
    }

    container.appendChild(el('div', { className: 'page-header' },
      el('div', {},
        el('h1', { text: camera.name || camera.id }),
        el('div', { className: 'action-row', style: 'margin-top:6px;align-items:center;' },
          statusBadgeEl,
          statusMetaEl,
        ),
      ),
      el('div', { className: 'action-row' }, ...headerButtons),
    ));

    // Live panel
    let liveCard;
    if (camera.removed) {
      liveCard = el('div', { className: 'card' },
        el('h3', { style: 'margin-top:0', text: 'Live View' }),
        el('div', { className: 'alert warn', text: 'Removed — recordings only. Live streaming is disabled for soft-removed cameras.' }),
      );
    } else if (!camera.enabled) {
      liveCard = el('div', { className: 'card' },
        el('h3', { style: 'margin-top:0', text: 'Live View' }),
        el('div', { className: 'alert', text: 'Camera is disabled. Enable it in Cameras to resume live view.' }),
      );
    } else {
      const liveVideo = el('video', {});
      const liveOverlay = el('div', { className: 'video-overlay' });
      const muteBtn = el('button', {
        type: 'button',
        className: 'small',
        text: 'Unmute',
        onclick: () => {
          muted = !muted;
          if (liveSession) liveSession.setMuted(muted);
          muteBtn.textContent = muted ? 'Unmute' : 'Mute';
        },
      });
      liveCard = el('div', { className: 'card' },
        el('div', { className: 'page-header', style: 'margin-bottom:8px;' },
          el('h3', { style: 'margin:0', text: 'Live View' }),
          muteBtn,
        ),
        el('div', { className: 'video-stage' }, liveVideo, liveOverlay),
      );
      const camWithStatus = { ...camera, status: ctx.getCameraStatus(camera.id) || camera.status };
      liveSession = createLiveSession(ctx, camWithStatus, liveVideo, liveOverlay, { muted: true });
    }

    // Playback panel
    playbackVideo = el('video', { controls: true, preload: 'metadata' });
    playbackVideo.addEventListener('ended', () => {
      if (!disposed) {
        playNextChronologicalSegment();
      }
    });
    playbackVideo.addEventListener('error', () => {
      if (!disposed && currentSegmentId) {
        inspectSegmentFailure(currentSegmentId, null, playSeq);
      }
    });

    playbackStatusEl = el('div', { className: 'alert', style: 'display:none' });
    const playbackCard = el('div', { className: 'card player-card' },
      el('h3', { style: 'margin-top:0', text: 'Recording Playback' }),
      playbackStatusEl,
      playbackVideo,
    );

    container.appendChild(el('div', { className: 'camera-view-grid' }, liveCard, playbackCard));

    // Timeline section
    const dateInput = el('input', { type: 'date', value: todayInputValue() });
    dateInput.addEventListener('change', () => loadTimeline(dateInput.value));

    timelineAreaEl = el('div', {});
    container.appendChild(el('div', { className: 'card' },
      el('div', { className: 'timeline-controls' },
        el('h3', { style: 'margin:0', text: '24h Timeline' }),
        dateInput,
        el('button', {
          type: 'button',
          text: 'Reload Day',
          onclick: () => loadTimeline(dateInput.value),
        }),
      ),
      timelineAreaEl,
    ));

    updateHeaderStatus(ctx.getCameraStatus(camera.id) || camera.status);
  }

  clearEl(container);
  container.appendChild(el('div', { className: 'muted', text: 'Loading camera...' }));

  try {
    const allCams = await ctx.apiFetch('/api/v1/cameras?include_removed=true');
    if (disposed) return cleanup;
    camera = allCams.find((c) => c.id === cameraId) || null;
    if (!camera) {
      clearEl(container);
      container.appendChild(el('div', { className: 'card' },
        el('div', { className: 'alert error', text: `Camera "${cameraId}" was not found.` }),
        el('button', { type: 'button', text: 'Back to Cameras', onclick: () => ctx.navigate('/cameras') }),
      ));
      return cleanup;
    }
    unsub = ctx.subscribeStatus((ev) => {
      if (disposed || !camera) return;
      if (ev.type === 'camera_status' && ev.camera_id === camera.id) {
        camera.status = ev.status || null;
        updateHeaderStatus(camera.status);
      } else if ((ev.type === 'status' || ev.type === 'system_status') && ev.cameras) {
        camera.status = ev.cameras[camera.id] || null;
        updateHeaderStatus(camera.status);
      }
    });
    renderShell();
    await loadTimeline(todayInputValue());
  } catch (err) {
    if (!disposed) {
      clearEl(container);
      container.appendChild(el('div', { className: 'alert error', text: err.message }));
    }
  }

  return cleanup;
}
