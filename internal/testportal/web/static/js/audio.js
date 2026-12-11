// Browser audio of the test portal's call detail page (docs/test-portal-design.md §4.8).
//
// HTML contract. The call detail page (WP4) renders, outside any element that htmx polling
// replaces:
//
//   <div id="audio" class="card" data-call-id="{id}" data-ws-url="/calls/{id}/audio">
//     <button id="audio-listen" class="btn">Listen</button>
//     <button id="audio-talk" class="btn">Talk</button>
//     <span id="audio-status"></span>
//   </div>
//
// and loads this file with defer on that page only, naming the worklet's URL on the tag:
//
//   <script src="{{static "js/audio.js"}}" data-worklet="{{static "js/worklet.js"}}" defer></script>
//
// (without data-worklet, /static/js/worklet.js is used). The CSRF token for the hello
// message is read from the layout's <body hx-headers='{"X-CSRF-Token":"…"}'>.
//
// "Listen" plays the edge's audio in every media mode; "Talk" also sends the microphone, which
// the server relays only in browser mode, so Talk is enabled only in browser mode (or while
// talking, to stop). The mode is the last one heard: #call-detail's data-mode (rendered by
// the server, refreshed by htmx) or the "state" message on the audio socket. Pressing the active button again stops; a double
// click on a button that is still connecting counts once. The
// WebSocket URL is built from location (wss: on https:). This script writes, on #audio:
//   data-state      idle | connecting | listening | talking | closed
//   data-rx-rms     RMS (0..1) of the audio played, about every 100 ms
//   data-tx-frames  number of 20 ms frames sent to the server
//   data-underruns  playback underruns
//   data-trims      times the playback latency was capped (old audio dropped)
// and a short status text in #audio-status. No inline script, no eval (CSP script-src 'self').
"use strict";

(function () {
  const box = document.getElementById("audio");
  if (!box) return;
  const listenBtn = document.getElementById("audio-listen");
  const talkBtn = document.getElementById("audio-talk");
  const status = document.getElementById("audio-status");
  const script = document.currentScript;
  const workletURL = (script && script.dataset.worklet) || "/static/js/worklet.js";

  let ctx = null;
  let node = null;
  let mic = null;
  let ws = null;
  let talking = false;
  let txFrames = 0;
  let mode = "";
  let wsState = "";

  function setStatus(text) {
    if (status) status.textContent = text;
  }

  function setState(s) {
    box.dataset.state = s;
    syncTalk();
  }

  function csrfToken() {
    try {
      const h = JSON.parse(document.body.getAttribute("hx-headers") || "{}");
      return h["X-CSRF-Token"] || "";
    } catch (e) {
      return "";
    }
  }

  function wsURL() {
    const path = box.dataset.wsUrl || "/calls/" + encodeURIComponent(box.dataset.callId || "") + "/audio";
    return (location.protocol === "https:" ? "wss://" : "ws://") + location.host + path;
  }

  function describe() {
    const parts = [];
    if (talking) parts.push("talking"); else if (ws) parts.push("listening");
    if (mode) parts.push("mode " + mode);
    if (wsState) parts.push("edge socket " + wsState);
    if (talking && mode && mode !== "browser") parts.push("(talk is sent only in browser mode)");
    setStatus(parts.join(", "));
  }

  // gen is bumped by every start and stop: a start whose generation is no longer current
  // (the tester clicked again while it was connecting) cleans up after itself and leaves
  // the newer one alone.
  let gen = 0;
  let wantTalk = false; // what the current (or connecting) start is for

  function stop(text) {
    gen++;
    if (ws) {
      ws.onopen = ws.onmessage = ws.onclose = null;
      try { ws.close(1000, "stopped"); } catch (e) { /* already closed */ }
    }
    ws = null;
    if (mic) mic.getTracks().forEach((t) => t.stop());
    mic = null;
    if (ctx) ctx.close();
    ctx = null;
    node = null;
    talking = false;
    listenBtn.classList.remove("active");
    talkBtn.classList.remove("active");
    setState(text === "call ended" ? "closed" : "idle");
    setStatus(text || "");
  }

  async function start(talk) {
    stop("");
    const my = ++gen;
    wantTalk = talk;
    txFrames = 0;
    box.dataset.txFrames = "0";
    box.dataset.rxRms = "0";
    box.dataset.underruns = "0";
    box.dataset.trims = "0";
    setState("connecting");
    setStatus("connecting…");
    (talk ? talkBtn : listenBtn).classList.add("active");
    // The context, worklet node and microphone stay local until set-up is done, so that a
    // stop (or a newer start) during the awaits cannot close what this start still uses.
    let c = null;
    let n = null;
    let m = null;
    const release = () => {
      if (m) m.getTracks().forEach((t) => t.stop());
      if (c) c.close();
    };
    try {
      c = new AudioContext();
      await c.audioWorklet.addModule(workletURL);
      if (my !== gen) { release(); return; }
      n = new AudioWorkletNode(c, "tp-audio", { numberOfInputs: 1, numberOfOutputs: 1, outputChannelCount: [1] });
      n.connect(c.destination);
      if (talk) {
        m = await navigator.mediaDevices.getUserMedia({ audio: { echoCancellation: true, noiseSuppression: true } });
        if (my !== gen) { release(); return; }
        c.createMediaStreamSource(m).connect(n);
      }
    } catch (e) {
      release();
      if (my === gen) stop("audio not available: " + (e && e.message ? e.message : e));
      return;
    }
    ctx = c;
    node = n;
    mic = m;
    talking = talk;
    node.port.onmessage = (e) => {
      const msg = e.data;
      if (msg.type === "capture") {
        if (talking && ws && ws.readyState === WebSocket.OPEN) {
          ws.send(msg.pcm);
          txFrames++;
          box.dataset.txFrames = String(txFrames);
        }
      } else if (msg.type === "levels") {
        box.dataset.rxRms = msg.rx.toFixed(4);
        box.dataset.underruns = String(msg.underruns);
        box.dataset.trims = String(msg.trims || 0);
      }
    };
    const sock = new WebSocket(wsURL());
    ws = sock;
    sock.binaryType = "arraybuffer";
    sock.onopen = () => {
      if (my !== gen) return;
      sock.send(JSON.stringify({ type: "hello", csrf: csrfToken(), talk: talk }));
      setState(talk ? "talking" : "listening");
      describe();
    };
    sock.onmessage = (e) => {
      if (my !== gen) return;
      if (e.data instanceof ArrayBuffer) {
        if (node) node.port.postMessage({ type: "play", pcm: e.data }, [e.data]);
        return;
      }
      let msg;
      try { msg = JSON.parse(e.data); } catch (err) { return; }
      if (msg.type === "state") {
        mode = msg.mode || "";
        wsState = msg.ws || "";
        describe();
        syncTalk();
      } else if (msg.type === "bye") {
        stop("call ended");
      }
    };
    sock.onclose = (e) => {
      if (my !== gen) return;
      const why = {
        1008: "refused: the page is out of date, reload it",
        1013: "refused: too many audio connections",
        4000: "another browser took over this call's audio",
      }[e.code];
      stop(why || "disconnected (" + e.code + ")");
    };
  }

  // A second click on the button that is still connecting (a double click) is ignored; a
  // click on the other button while connecting switches to it; a click on the active
  // button stops.
  listenBtn.addEventListener("click", () => {
    const st = box.dataset.state;
    if (st === "connecting" && !wantTalk) return;
    if (st === "listening") stop(""); else start(false);
  });
  talkBtn.addEventListener("click", () => {
    const st = box.dataset.state;
    if (st === "connecting" && wantTalk) return;
    if (st === "talking") stop(""); else start(true);
  });
  let ended = false;

  // syncTalk enables Talk in browser mode, and while talking (so that it can stop).
  function syncTalk() {
    const st = box.dataset.state;
    const active = st === "talking" || (st === "connecting" && wantTalk);
    talkBtn.disabled = ended || (!active && mode !== "browser");
    talkBtn.title = talkBtn.disabled && !ended ? "Talk works only in browser media mode" : "";
  }

  // syncCall reads #call-detail (rendered by the server, refreshed by htmx polls and call
  // actions): its media mode, and whether the call has ended. When it has, the audio stops
  // and both buttons are disabled.
  function syncCall() {
    const detail = document.getElementById("call-detail");
    if (!detail) return;
    if (detail.dataset.mode) mode = detail.dataset.mode;
    if (detail.dataset.live === "false") {
      ended = true;
      const st = box.dataset.state;
      if (st !== "idle" && st !== "closed") stop("call ended");
      listenBtn.disabled = true;
    }
    syncTalk();
  }
  document.body.addEventListener("htmx:afterSettle", syncCall);

  setState("idle");
  syncCall();
})();
