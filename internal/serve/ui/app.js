(() => {
  const FRAME_VIDEO = 0x01;
  const FRAME_AUDIO = 0x02;
  const AUDIO_RATE = 48000;

  const gridEl = document.getElementById("ghost-grid");
  const titleEl = document.getElementById("lan-title");
  const metaEl = document.getElementById("lan-meta");
  const gridBtn = document.getElementById("grid-btn");

  let lanInfo = null;
  let focusGhost = "";
  const sessions = new Map();

  class AudioPlayer {
    constructor() {
      this.ctx = null;
      this.nextTime = 0;
      this.muted = true;
    }

    toggle() {
      if (this.muted) {
        if (!this.ctx) {
          this.ctx = new AudioContext({ sampleRate: AUDIO_RATE });
        }
        if (this.ctx.state === "suspended") {
          this.ctx.resume();
        }
        this.nextTime = this.ctx.currentTime + 0.06;
        this.muted = false;
      } else {
        this.muted = true;
      }
      return !this.muted;
    }

    pushPCM(uint8Bytes) {
      if (this.muted || !this.ctx || uint8Bytes.byteLength < 4) {
        return;
      }
      const view = new DataView(
        uint8Bytes.buffer,
        uint8Bytes.byteOffset,
        uint8Bytes.byteLength
      );
      const frames = Math.floor(uint8Bytes.byteLength / 4);
      const buf = this.ctx.createBuffer(2, frames, AUDIO_RATE);
      const left = buf.getChannelData(0);
      const right = buf.getChannelData(1);
      for (let i = 0; i < frames; i++) {
        left[i] = view.getInt16(i * 4, true) / 32768;
        right[i] = view.getInt16(i * 4 + 2, true) / 32768;
      }

      const now = this.ctx.currentTime;
      if (this.nextTime < now || this.nextTime > now + 0.25) {
        this.nextTime = now + 0.06;
      }
      const src = this.ctx.createBufferSource();
      src.buffer = buf;
      src.connect(this.ctx.destination);
      src.start(this.nextTime);
      this.nextTime += buf.duration;
    }

    close() {
      this.muted = true;
      if (this.ctx) {
        this.ctx.close().catch(() => {});
        this.ctx = null;
      }
    }
  }

  function closeAllSessions() {
    for (const s of sessions.values()) {
      s.ws.close();
      s.audio.close();
    }
    sessions.clear();
  }

  function scaleCoords(canvas, ghost, clientX, clientY) {
    const rect = canvas.getBoundingClientRect();
    if (rect.width <= 0 || rect.height <= 0) {
      return { x: 0, y: 0 };
    }
    const x = Math.max(0, Math.min(ghost.width - 1, Math.round(((clientX - rect.left) / rect.width) * ghost.width)));
    const y = Math.max(0, Math.min(ghost.height - 1, Math.round(((clientY - rect.top) / rect.height) * ghost.height)));
    return { x, y };
  }

  function attachGhostCard(ghost) {
    const card = document.createElement("section");
    card.className = "ghost-card";
    card.setAttribute("aria-label", `Ghost ${ghost.name}`);

    const header = document.createElement("div");
    header.className = "ghost-header";

    const titleWrap = document.createElement("div");
    titleWrap.className = "ghost-title";
    const nameSpan = document.createElement("span");
    nameSpan.textContent = ghost.name;
    const subSpan = document.createElement("span");
    subSpan.className = "ghost-sub";
    subSpan.textContent = `${ghost.ip} (${ghost.display})`;
    titleWrap.append(nameSpan, subSpan);

    const controls = document.createElement("div");
    controls.className = "ghost-controls";

    const statsBadge = document.createElement("span");
    statsBadge.className = "stats-badge";
    statsBadge.textContent = "connecting...";

    const audio = new AudioPlayer();
    const audioBtn = document.createElement("button");
    audioBtn.type = "button";
    audioBtn.className = "btn";
    audioBtn.textContent = lanInfo.audio_null ? "Audio: Muted" : "No Audio";
    audioBtn.disabled = !lanInfo.audio_null;
    audioBtn.addEventListener("click", () => {
      const unmuted = audio.toggle();
      audioBtn.textContent = unmuted ? "Audio: On" : "Audio: Muted";
      audioBtn.classList.toggle("active", unmuted);
    });

    const focusBtn = document.createElement("button");
    focusBtn.type = "button";
    focusBtn.className = "btn";
    focusBtn.textContent = focusGhost ? "Grid" : "Focus";
    focusBtn.addEventListener("click", () => {
      focusGhost = focusGhost === ghost.name ? "" : ghost.name;
      render();
    });

    controls.append(statsBadge, audioBtn, focusBtn);
    header.append(titleWrap, controls);

    const wrap = document.createElement("div");
    wrap.className = "screen-wrap";

    const canvas = document.createElement("canvas");
    canvas.className = "screen-canvas";
    canvas.width = ghost.width;
    canvas.height = ghost.height;
    canvas.tabIndex = 0;
    canvas.setAttribute("aria-label", `${ghost.name} virtual screen`);
    wrap.append(canvas);

    card.append(header, wrap);
    gridEl.append(card);

    const ctx2d = canvas.getContext("2d");
    const proto = location.protocol === "https:" ? "wss:" : "ws:";
    const ws = new WebSocket(`${proto}//${location.host}/ws/ghost/${encodeURIComponent(ghost.name)}`);
    ws.binaryType = "arraybuffer";

    let decoding = false;
    ws.addEventListener("message", async (ev) => {
      if (typeof ev.data === "string") {
        try {
          const msg = JSON.parse(ev.data);
          if (msg.type === "stats") {
            statsBadge.textContent = `${msg.fps.toFixed(1)} fps | ${msg.capture_ms} ms`;
          }
        } catch {}
        return;
      }

      const bytes = new Uint8Array(ev.data);
      if (bytes.length < 2) return;
      const kind = bytes[0];
      const payload = bytes.subarray(1);

      if (kind === FRAME_AUDIO) {
        audio.pushPCM(payload);
        return;
      }

      if (kind === FRAME_VIDEO && !decoding) {
        decoding = true;
        try {
          const blob = new Blob([payload], { type: "image/jpeg" });
          const bmp = await createImageBitmap(blob);
          ctx2d.drawImage(bmp, 0, 0, canvas.width, canvas.height);
          bmp.close();
        } catch {
        } finally {
          decoding = false;
        }
      }
    });

    ws.addEventListener("close", () => {
      statsBadge.textContent = "disconnected";
    });

    const sendEvent = (obj) => {
      if (ws.readyState === WebSocket.OPEN) {
        ws.send(JSON.stringify(obj));
      }
    };

    let lastMove = 0;
    canvas.addEventListener("mousemove", (e) => {
      const now = performance.now();
      if (now - lastMove < 30) return;
      lastMove = now;
      const pos = scaleCoords(canvas, ghost, e.clientX, e.clientY);
      sendEvent({ type: "mousemove", x: pos.x, y: pos.y });
    });

    canvas.addEventListener("mousedown", (e) => {
      canvas.focus();
      const pos = scaleCoords(canvas, ghost, e.clientX, e.clientY);
      sendEvent({ type: "mousedown", x: pos.x, y: pos.y, button: e.button + 1 });
    });

    canvas.addEventListener("mouseup", (e) => {
      const pos = scaleCoords(canvas, ghost, e.clientX, e.clientY);
      sendEvent({ type: "mouseup", x: pos.x, y: pos.y, button: e.button + 1 });
    });

    canvas.addEventListener("contextmenu", (e) => e.preventDefault());

    canvas.addEventListener(
      "wheel",
      (e) => {
        e.preventDefault();
        const pos = scaleCoords(canvas, ghost, e.clientX, e.clientY);
        sendEvent({ type: "wheel", x: pos.x, y: pos.y, deltaY: Math.round(e.deltaY) });
      },
      { passive: false }
    );

    canvas.addEventListener("keydown", (e) => {
      e.preventDefault();
      sendEvent({
        type: "keydown",
        key: e.key,
        ctrl: e.ctrlKey,
        alt: e.altKey,
        shift: e.shiftKey,
        meta: e.metaKey,
      });
    });

    sessions.set(ghost.name, { ws, audio });
  }

  function render() {
    closeAllSessions();
    gridEl.innerHTML = "";

    const list = focusGhost
      ? lanInfo.ghosts.filter((g) => g.name === focusGhost)
      : lanInfo.ghosts;

    gridEl.classList.toggle("single", list.length <= 1);
    gridBtn.hidden = !focusGhost || lanInfo.ghosts.length <= 1;

    for (const ghost of list) {
      attachGhostCard(ghost);
    }
  }

  gridBtn.addEventListener("click", () => {
    focusGhost = "";
    render();
  });

  async function init() {
    const res = await fetch("/api/info");
    lanInfo = await res.json();
    focusGhost = lanInfo.selected_ghost || "";
    titleEl.textContent = `ghostlan serve — ${lanInfo.lan}`;
    metaEl.textContent = `${lanInfo.ghosts.length} ghost(s) | ${lanInfo.audio_null ? "audio ready" : "video only"} | ${lanInfo.fps} fps`;
    render();
  }

  init().catch((err) => {
    metaEl.textContent = `failed to load: ${err.message}`;
  });
})();
