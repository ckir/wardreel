// Interactive motion zone polygon editor, sensitivity settings, and live SSE motion meter.

function clamp01(v) {
  return Math.max(0, Math.min(1, v));
}

function pointInPolygon(px, py, pts) {
  let inside = false;
  for (let i = 0, j = pts.length - 1; i < pts.length; j = i++) {
    const xi = pts[i][0], yi = pts[i][1];
    const xj = pts[j][0], yj = pts[j][1];
    const intersect = ((yi > py) !== (yj > py)) &&
      (px < ((xj - xi) * (py - yi)) / ((yj - yi) || 1e-12) + xi);
    if (intersect) inside = !inside;
  }
  return inside;
}

function parseZonePoints(z) {
  if (Array.isArray(z.points) && z.points.length >= 3) {
    return z.points.map((p) => [Number(p[0]), Number(p[1])]);
  }
  if (z.points_json) {
    try {
      const parsed = JSON.parse(z.points_json);
      if (Array.isArray(parsed)) {
        return parsed.map((p) => Array.isArray(p) ? [Number(p[0]), Number(p[1])] : [Number(p.x), Number(p.y)]);
      }
    } catch {
      return [];
    }
  }
  return [];
}

export async function mountZonesView(container, ctx, cameraId) {
  const { el, clearEl } = ctx;
  let disposed = false;
  let camera = null;
  let zones = [];
  let selectedIndex = -1;
  let drawMode = null; // null | 'include' | 'exclude'
  let draftPoints = [];
  let dragVertex = null; // { zoneIdx, ptIdx }

  let snapshotImg = null;
  let snapshotURL = null;
  let snapshotSeq = 0;
  let unsub = null;
  let removeListeners = () => {};
  let snapshotMessageEl = null;
  let canvasEl = null;
  let zoneListEl = null;
  let editorControlsEl = null;
  let meterBoxEl = null;
  let zonePercentInput = null;

  function revokeSnapshotURL() {
    if (snapshotURL) {
      URL.revokeObjectURL(snapshotURL);
      snapshotURL = null;
    }
  }

  function nextZoneName(mode) {
    const prefix = mode === 'exclude' ? 'exclude' : 'zone';
    let n = 1;
    const used = new Set(zones.map((z) => z.name));
    while (used.has(`${prefix}-${n}`)) n++;
    return `${prefix}-${n}`;
  }

  function canvasCoords(evt) {
    const rect = canvasEl.getBoundingClientRect();
    const x = clamp01((evt.clientX - rect.left) / (rect.width || 1));
    const y = clamp01((evt.clientY - rect.top) / (rect.height || 1));
    return [Number(x.toFixed(4)), Number(y.toFixed(4))];
  }

  function drawCanvas() {
    if (!canvasEl) return;
    const w = canvasEl.width;
    const h = canvasEl.height;
    const g = canvasEl.getContext('2d');
    g.clearRect(0, 0, w, h);

    if (snapshotImg && snapshotImg.complete && snapshotImg.naturalWidth > 0) {
      g.drawImage(snapshotImg, 0, 0, w, h);
    } else {
      g.fillStyle = '#0a0d14';
      g.fillRect(0, 0, w, h);
      g.strokeStyle = '#1b2230';
      g.lineWidth = 1;
      for (let gx = 0; gx < w; gx += 48) {
        g.beginPath();
        g.moveTo(gx, 0);
        g.lineTo(gx, h);
        g.stroke();
      }
      for (let gy = 0; gy < h; gy += 48) {
        g.beginPath();
        g.moveTo(0, gy);
        g.lineTo(w, gy);
        g.stroke();
      }
    }

    zones.forEach((z, idx) => {
      if (!z.points || z.points.length < 3) return;
      const isInclude = z.mode === 'include';
      const isSelected = idx === selectedIndex;

      g.beginPath();
      z.points.forEach(([nx, ny], i) => {
        const px = nx * w;
        const py = ny * h;
        if (i === 0) g.moveTo(px, py);
        else g.lineTo(px, py);
      });
      g.closePath();

      g.fillStyle = isInclude
        ? (isSelected ? 'rgba(46, 204, 113, 0.32)' : 'rgba(46, 204, 113, 0.18)')
        : (isSelected ? 'rgba(231, 76, 60, 0.34)' : 'rgba(231, 76, 60, 0.20)');
      g.fill();

      g.strokeStyle = isSelected ? '#ffffff' : (isInclude ? '#2ecc71' : '#e74c3c');
      g.lineWidth = isSelected ? 2.5 : 1.75;
      g.stroke();

      // Label at centroid
      let cx = 0, cy = 0;
      for (const [nx, ny] of z.points) {
        cx += nx;
        cy += ny;
      }
      cx = (cx / z.points.length) * w;
      cy = (cy / z.points.length) * h;
      g.font = '600 13px sans-serif';
      g.fillStyle = 'rgba(0, 0, 0, 0.72)';
      const label = `${z.name} (${z.mode})`;
      const tw = g.measureText(label).width;
      g.fillRect(cx - tw / 2 - 5, cy - 11, tw + 10, 20);
      g.fillStyle = '#f0f4fa';
      g.textAlign = 'center';
      g.textBaseline = 'middle';
      g.fillText(label, cx, cy - 1);

      if (isSelected) {
        for (const [nx, ny] of z.points) {
          g.beginPath();
          g.arc(nx * w, ny * h, 5, 0, Math.PI * 2);
          g.fillStyle = '#ffffff';
          g.fill();
          g.strokeStyle = '#0d1016';
          g.lineWidth = 1.5;
          g.stroke();
        }
      }
    });

    if (drawMode && draftPoints.length > 0) {
      g.beginPath();
      draftPoints.forEach(([nx, ny], i) => {
        const px = nx * w;
        const py = ny * h;
        if (i === 0) g.moveTo(px, py);
        else g.lineTo(px, py);
      });
      g.strokeStyle = drawMode === 'include' ? '#6ef0a3' : '#ff8b80';
      g.lineWidth = 2;
      g.setLineDash([6, 4]);
      g.stroke();
      g.setLineDash([]);

      draftPoints.forEach(([nx, ny], i) => {
        g.beginPath();
        g.arc(nx * w, ny * h, i === 0 ? 6 : 4, 0, Math.PI * 2);
        g.fillStyle = i === 0 ? '#f5b041' : '#ffffff';
        g.fill();
      });
    }
  }

  function commitDraft() {
    if (!drawMode || draftPoints.length < 3) {
      ctx.showToast('A polygon needs at least 3 vertices.', 'error');
      return;
    }
    zones.push({
      name: nextZoneName(drawMode),
      mode: drawMode,
      points: draftPoints.map((p) => [...p]),
    });
    selectedIndex = zones.length - 1;
    drawMode = null;
    draftPoints = [];
    renderZoneSidebar();
    drawCanvas();
  }

  function cancelDraft() {
    drawMode = null;
    draftPoints = [];
    renderZoneSidebar();
    drawCanvas();
  }

  function renderZoneSidebar() {
    if (!zoneListEl || !editorControlsEl || disposed) return;
    clearEl(editorControlsEl);

    const toolbar = el('div', { className: 'action-row', style: 'margin-bottom:10px;' },
      el('button', {
        type: 'button',
        className: drawMode === 'include' ? 'primary small' : 'small',
        text: 'Draw Include',
        onclick: () => {
          drawMode = 'include';
          draftPoints = [];
          renderZoneSidebar();
          drawCanvas();
        },
      }),
      el('button', {
        type: 'button',
        className: drawMode === 'exclude' ? 'primary small' : 'small',
        text: 'Draw Exclude',
        onclick: () => {
          drawMode = 'exclude';
          draftPoints = [];
          renderZoneSidebar();
          drawCanvas();
        },
      }),
    );

    if (drawMode) {
      toolbar.appendChild(el('button', {
        type: 'button',
        className: 'small primary',
        text: `Finish (${draftPoints.length} pts)`,
        disabled: draftPoints.length < 3,
        onclick: commitDraft,
      }));
      toolbar.appendChild(el('button', {
        type: 'button',
        className: 'small',
        text: 'Cancel',
        onclick: cancelDraft,
      }));
    }

    editorControlsEl.appendChild(toolbar);

    if (drawMode) {
      editorControlsEl.appendChild(el('div', {
        className: 'alert warn',
        text: `Drawing ${drawMode} zone: click points on snapshot (at least 3), then click Finish or click the orange start vertex.`,
      }));
    }

    if (selectedIndex >= 0 && zones[selectedIndex]) {
      const z = zones[selectedIndex];
      const nameInput = el('input', { type: 'text', value: z.name });
      nameInput.addEventListener('input', () => {
        z.name = nameInput.value;
        drawCanvas();
        renderZoneListOnly();
      });

      const modeSelect = el('select', {},
        el('option', { value: 'include', text: 'include' }),
        el('option', { value: 'exclude', text: 'exclude' }),
      );
      modeSelect.value = z.mode;
      modeSelect.addEventListener('change', () => {
        z.mode = modeSelect.value;
        drawCanvas();
        renderZoneListOnly();
      });

      editorControlsEl.appendChild(el('div', { className: 'card', style: 'margin-bottom:10px;padding:10px;' },
        el('div', { className: 'form-grid' },
          el('div', { className: 'field' },
            el('label', { text: 'Selected Zone Name' }),
            nameInput,
          ),
          el('div', { className: 'field' },
            el('label', { text: 'Mode' }),
            modeSelect,
          ),
          el('div', { className: 'action-row' },
            el('button', {
              type: 'button',
              className: 'danger small',
              text: 'Delete Zone',
              onclick: () => {
                zones.splice(selectedIndex, 1);
                selectedIndex = -1;
                renderZoneSidebar();
                drawCanvas();
              },
            }),
          ),
        ),
      ));
    }

    renderZoneListOnly();
  }

  function renderZoneListOnly() {
    if (!zoneListEl || disposed) return;
    clearEl(zoneListEl);
    if (zones.length === 0) {
      zoneListEl.appendChild(el('div', {
        className: 'muted',
        text: 'No polygons configured — full frame is monitored when motion mode is enabled.',
      }));
      return;
    }
    zones.forEach((z, idx) => {
      zoneListEl.appendChild(el('button', {
        type: 'button',
        className: `list-item${idx === selectedIndex ? ' active' : ''}`,
        onclick: () => {
          selectedIndex = idx;
          drawMode = null;
          draftPoints = [];
          renderZoneSidebar();
          drawCanvas();
        },
      },
        el('span', { text: z.name || '(unnamed)' }),
        el('span', {
          className: `badge ${z.mode === 'include' ? 'ok' : 'danger'}`,
          text: `${z.mode} (${z.points.length} pts)`,
        }),
      ));
    });
  }

  function renderMotionMeter(st) {
    if (!meterBoxEl || disposed) return;
    clearEl(meterBoxEl);
    const state = (st && st.motion_state) || 'unknown';
    const reason = (st && st.motion_reason) || '';
    const scores = (st && st.motion_scores) || {};
    const fallbackThreshold = (camera && Number.isFinite(Number(camera.motion_zone_percent)))
      ? Number(camera.motion_zone_percent)
      : 1;
    const rawThreshold = zonePercentInput ? String(zonePercentInput.value ?? '').trim() : '';
    const parsedThreshold = rawThreshold === '' ? NaN : Number(rawThreshold);
    const threshold = Number.isFinite(parsedThreshold) ? parsedThreshold : fallbackThreshold;

    const badgeClass = state === 'active' ? 'ok' : (state === 'unavailable' ? 'danger' : 'accent');
    meterBoxEl.appendChild(el('div', { className: 'action-row', style: 'margin-bottom:8px;align-items:center;' },
      el('span', { className: `badge ${badgeClass}`, text: `Motion: ${state}` }),
      reason ? el('span', { className: 'muted', text: reason }) : null,
    ));

    const entries = Object.entries(scores);
    if (entries.length === 0) {
      meterBoxEl.appendChild(el('div', { className: 'muted', text: 'Waiting for motion score samples...' }));
      return;
    }

    for (const [zoneName, score] of entries) {
      const pct = Math.max(0, Math.min(100, Number(score) || 0));
      const fill = el('div', { className: `meter-fill${pct >= threshold ? ' active' : ''}` });
      fill.style.width = `${pct}%`;

      const bar = el('div', { className: 'meter-bar' }, fill);
      if (Number.isFinite(threshold) && threshold > 0 && threshold <= 100) {
        const marker = el('div', { className: 'meter-threshold', title: `Threshold ${threshold}%` });
        marker.style.left = `${threshold}%`;
        bar.appendChild(marker);
      }

      meterBoxEl.appendChild(el('div', { className: 'meter-row' },
        el('div', { className: 'meter-head' },
          el('span', { text: zoneName }),
          el('span', { className: 'mono', text: `${pct.toFixed(2)}%` }),
        ),
        bar,
      ));
    }
  }

  async function loadSnapshot() {
    if (!snapshotMessageEl || disposed) return;
    const mySeq = ++snapshotSeq;
    snapshotMessageEl.className = 'muted';
    snapshotMessageEl.textContent = 'Loading snapshot...';
    try {
      const res = await fetch(`/api/v1/cameras/${encodeURIComponent(cameraId)}/snapshot?t=${Date.now()}`, {
        method: 'GET',
        credentials: 'same-origin',
      });
      if (disposed || mySeq !== snapshotSeq) return;
      if (res.status === 401) {
        ctx.onUnauthorized();
        return;
      }
      if (!res.ok) {
        let msg = `Snapshot unavailable (${res.status})`;
        try {
          const body = await res.json();
          if (body && body.error) msg = `Snapshot unavailable (${res.status}): ${body.error}`;
        } catch {
          // Ignore non-JSON bodies.
        }
        if (disposed || mySeq !== snapshotSeq) return;
        snapshotImg = null;
        revokeSnapshotURL();
        snapshotMessageEl.className = 'alert warn';
        snapshotMessageEl.textContent = msg;
        drawCanvas();
        return;
      }

      const blob = await res.blob();
      if (disposed || mySeq !== snapshotSeq) return;
      const nextURL = URL.createObjectURL(blob);
      const img = new Image();
      img.onload = () => {
        if (disposed || mySeq !== snapshotSeq) {
          URL.revokeObjectURL(nextURL);
          return;
        }
        revokeSnapshotURL();
        snapshotURL = nextURL;
        snapshotImg = img;
        if (img.naturalWidth > 0 && img.naturalHeight > 0) {
          canvasEl.width = 960;
          canvasEl.height = Math.max(240, Math.round((960 * img.naturalHeight) / img.naturalWidth));
        }
        snapshotMessageEl.className = 'muted';
        snapshotMessageEl.textContent = `Snapshot ${img.naturalWidth}x${img.naturalHeight}`;
        drawCanvas();
      };
      img.onerror = () => {
        if (disposed || mySeq !== snapshotSeq) {
          URL.revokeObjectURL(nextURL);
          return;
        }
        URL.revokeObjectURL(nextURL);
        snapshotImg = null;
        revokeSnapshotURL();
        snapshotMessageEl.className = 'alert warn';
        snapshotMessageEl.textContent = 'Failed to decode snapshot JPEG.';
        drawCanvas();
      };
      img.src = nextURL;
    } catch {
      if (!disposed && mySeq === snapshotSeq) {
        snapshotImg = null;
        revokeSnapshotURL();
        snapshotMessageEl.className = 'alert warn';
        snapshotMessageEl.textContent = 'Failed to load snapshot.';
        drawCanvas();
      }
    }
  }

  async function saveZones() {
    for (const z of zones) {
      if (!z.name || !z.name.trim()) {
        ctx.showToast('Every zone must have a non-empty name.', 'error');
        return;
      }
      if (!z.points || z.points.length < 3) {
        ctx.showToast(`Zone "${z.name}" must have at least 3 points.`, 'error');
        return;
      }
    }
    const payload = zones.map((z) => ({
      name: z.name.trim(),
      mode: z.mode,
      points: z.points,
    }));
    try {
      const saved = await ctx.apiFetch(`/api/v1/cameras/${encodeURIComponent(cameraId)}/zones`, {
        method: 'PUT',
        body: payload,
      });
      zones = saved.map((z) => ({
        name: z.name,
        mode: z.mode,
        points: parseZonePoints(z),
      }));
      selectedIndex = -1;
      renderZoneSidebar();
      drawCanvas();
      ctx.showToast('Zones saved.', 'ok');
    } catch (err) {
      ctx.showToast(err.message, 'error');
    }
  }

  function renderView() {
    clearEl(container);

    container.appendChild(el('div', { className: 'page-header' },
      el('div', {},
        el('h1', { text: `Zone Editor — ${camera.name || camera.id}` }),
        el('div', { className: 'muted', text: `Motion mode: ${camera.motion_mode}` }),
      ),
      el('div', { className: 'action-row' },
        el('button', { type: 'button', text: 'Reload Snapshot', onclick: loadSnapshot }),
        el('button', {
          type: 'button',
          text: 'Camera View',
          onclick: () => ctx.navigate(`/cameras/${encodeURIComponent(camera.id)}`),
        }),
        el('button', { type: 'button', text: 'Back to Cameras', onclick: () => ctx.navigate('/cameras') }),
      ),
    ));

    snapshotMessageEl = el('div', { className: 'muted', style: 'margin-bottom:8px;' });
    canvasEl = el('canvas', { width: 960, height: 540 });

    canvasEl.addEventListener('mousedown', (evt) => {
      if (drawMode && evt.detail >= 2) {
        return;
      }
      const [nx, ny] = canvasCoords(evt);
      if (drawMode) {
        if (draftPoints.length >= 3) {
          const [fx, fy] = draftPoints[0];
          const dx = (nx - fx) * canvasEl.width;
          const dy = (ny - fy) * canvasEl.height;
          if (Math.hypot(dx, dy) <= 14) {
            commitDraft();
            return;
          }
        }
        if (draftPoints.length > 0) {
          const [lx, ly] = draftPoints[draftPoints.length - 1];
          const ldx = (nx - lx) * canvasEl.width;
          const ldy = (ny - ly) * canvasEl.height;
          if (Math.hypot(ldx, ldy) < 3) {
            return;
          }
        }
        draftPoints.push([nx, ny]);
        renderZoneSidebar();
        drawCanvas();
        return;
      }

      // Check vertex drag on selected polygon first
      if (selectedIndex >= 0 && zones[selectedIndex]) {
        const pts = zones[selectedIndex].points;
        for (let i = 0; i < pts.length; i++) {
          const dx = (nx - pts[i][0]) * canvasEl.width;
          const dy = (ny - pts[i][1]) * canvasEl.height;
          if (Math.hypot(dx, dy) <= 10) {
            dragVertex = { zoneIdx: selectedIndex, ptIdx: i };
            return;
          }
        }
      }

      // Select clicked polygon (topmost first)
      let hit = -1;
      for (let i = zones.length - 1; i >= 0; i--) {
        if (pointInPolygon(nx, ny, zones[i].points)) {
          hit = i;
          break;
        }
      }
      selectedIndex = hit;
      renderZoneSidebar();
      drawCanvas();
    });

    const onDragMove = (evt) => {
      if (!dragVertex || !zones[dragVertex.zoneIdx]) return;
      zones[dragVertex.zoneIdx].points[dragVertex.ptIdx] = canvasCoords(evt);
      drawCanvas();
    };
    window.addEventListener('mousemove', onDragMove);

    const stopDrag = () => {
      dragVertex = null;
    };
    window.addEventListener('mouseup', stopDrag);

    canvasEl.addEventListener('dblclick', () => {
      if (drawMode && draftPoints.length >= 3) {
        commitDraft();
      }
    });

    const leftCol = el('div', { className: 'card' },
      snapshotMessageEl,
      el('div', { className: 'canvas-wrap' }, canvasEl),
      el('div', {
        className: 'muted',
        style: 'margin-top:8px;font-size:12px;',
        text: 'Coordinates are normalised [0, 1]. Select a polygon to drag vertices.',
      }),
    );

    editorControlsEl = el('div', {});
    zoneListEl = el('div', { className: 'list-scroll', style: 'max-height:200px;' });

    // Sensitivity form
    const pxThreshRange = el('input', { type: 'range', min: 1, max: 255, value: camera.motion_pixel_threshold });
    const pxThreshNum = el('input', { type: 'number', min: 1, max: 255, value: camera.motion_pixel_threshold });
    pxThreshRange.addEventListener('input', () => { pxThreshNum.value = pxThreshRange.value; });
    pxThreshNum.addEventListener('input', () => { pxThreshRange.value = pxThreshNum.value; });

    const pctRange = el('input', { type: 'range', min: 0, max: 50, step: 0.1, value: camera.motion_zone_percent });
    zonePercentInput = el('input', { type: 'number', min: 0, max: 100, step: 0.1, value: camera.motion_zone_percent });
    pctRange.addEventListener('input', () => {
      zonePercentInput.value = pctRange.value;
      renderMotionMeter(ctx.getCameraStatus(camera.id) || camera.status);
    });
    zonePercentInput.addEventListener('input', () => {
      pctRange.value = zonePercentInput.value;
      renderMotionMeter(ctx.getCameraStatus(camera.id) || camera.status);
    });

    const startDelayInput = el('input', { type: 'number', min: 0, step: 50, value: camera.motion_start_delay_ms });
    const stopQuietInput = el('input', { type: 'number', min: 0, step: 100, value: camera.motion_stop_quiet_ms });

    const sensForm = el('form', {
      className: 'form-grid',
      onsubmit: async (e) => {
        e.preventDefault();
        try {
          const updated = await ctx.apiFetch(`/api/v1/cameras/${encodeURIComponent(cameraId)}`, {
            method: 'PUT',
            body: {
              motion_pixel_threshold: Number(pxThreshNum.value),
              motion_zone_percent: Number(zonePercentInput.value),
              motion_start_delay_ms: Number(startDelayInput.value),
              motion_stop_quiet_ms: Number(stopQuietInput.value),
            },
          });
          camera = updated;
          ctx.showToast('Motion sensitivity updated.', 'ok');
        } catch (err) {
          ctx.showToast(err.message, 'error');
        }
      },
    },
      el('div', { className: 'field' },
        el('label', { text: 'Pixel Threshold (1–255)' }),
        pxThreshRange,
        pxThreshNum,
      ),
      el('div', { className: 'field' },
        el('label', { text: 'Zone Percent Threshold (0–100%)' }),
        pctRange,
        zonePercentInput,
      ),
      el('div', { className: 'form-row' },
        el('div', { className: 'field' },
          el('label', { text: 'Start Delay (ms)' }),
          startDelayInput,
        ),
        el('div', { className: 'field' },
          el('label', { text: 'Stop Quiet (ms)' }),
          stopQuietInput,
        ),
      ),
      el('button', { type: 'submit', className: 'primary', text: 'Save Sensitivity' }),
    );

    meterBoxEl = el('div', {});

    const rightCol = el('div', { className: 'form-grid' },
      el('div', { className: 'card' },
        el('div', { className: 'page-header', style: 'margin-bottom:8px;' },
          el('h3', { style: 'margin:0', text: 'Zones' }),
          el('button', { type: 'button', className: 'primary small', text: 'Save Zones', onclick: saveZones }),
        ),
        editorControlsEl,
        zoneListEl,
      ),
      el('div', { className: 'card' },
        el('h3', { style: 'margin-top:0', text: 'Live Motion Meter' }),
        meterBoxEl,
      ),
      el('div', { className: 'card' },
        el('h3', { style: 'margin-top:0', text: 'Motion Sensitivity' }),
        sensForm,
      ),
    );

    container.appendChild(el('div', { className: 'zone-layout' }, leftCol, rightCol));
    renderZoneSidebar();
    drawCanvas();
    renderMotionMeter(ctx.getCameraStatus(camera.id) || camera.status);

    return () => {
      window.removeEventListener('mousemove', onDragMove);
      window.removeEventListener('mouseup', stopDrag);
    };
  }

  const cleanup = () => {
    disposed = true;
    if (unsub) {
      unsub();
      unsub = null;
    }
    removeListeners();
    removeListeners = () => {};
    revokeSnapshotURL();
  };
  if (typeof ctx.onDispose === 'function') {
    ctx.onDispose(cleanup);
  }

  clearEl(container);
  container.appendChild(el('div', { className: 'muted', text: 'Loading zone editor...' }));

  try {
    const [camData, zoneData] = await Promise.all([
      ctx.apiFetch(`/api/v1/cameras/${encodeURIComponent(cameraId)}`),
      ctx.apiFetch(`/api/v1/cameras/${encodeURIComponent(cameraId)}/zones`),
    ]);
    if (disposed) return cleanup;
    camera = camData;
    zones = zoneData.map((z) => ({
      name: z.name,
      mode: z.mode,
      points: parseZonePoints(z),
    }));
    unsub = ctx.subscribeStatus((ev) => {
      if (disposed || !camera) return;
      if (ev.type === 'camera_status' && ev.camera_id === camera.id) {
        camera.status = ev.status || null;
        renderMotionMeter(camera.status);
      } else if ((ev.type === 'status' || ev.type === 'system_status') && ev.cameras) {
        camera.status = ev.cameras[camera.id] || null;
        renderMotionMeter(camera.status);
      }
    });
    removeListeners = renderView();
    await loadSnapshot();
  } catch (err) {
    if (!disposed) {
      clearEl(container);
      container.appendChild(el('div', { className: 'card' },
        el('div', { className: 'alert error', text: err.message }),
        el('button', { type: 'button', text: 'Back to Cameras', onclick: () => ctx.navigate('/cameras') }),
      ));
    }
  }

  return cleanup;
}
