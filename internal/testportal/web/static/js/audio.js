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
// the server relays only in browser mode. Pressing the active button again stops. The
// WebSocket URL is built from location (wss: on https:). This script writes, on #audio:
//   data-state      idle | connecting | listening | talking | closed
//   data-rx-rms     RMS (0..1) of the audio played, about every 100 ms
//   data-tx-frames  number of 20 ms frames sent to the server
//   data-underruns  playback underruns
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

  function stop(text) {
    if (ws) {
      ws.onclose = null;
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
    talking = talk;
    txFrames = 0;
    box.dataset.txFrames = "0";
    box.dataset.rxRms = "0";
    box.dataset.underruns = "0";
    setState("connecting");
    setStatus("connecting…");
    (talk ? talkBtn : listenBtn).classList.add("active");
    try {
      ctx = new AudioContext();
      await ctx.audioWorklet.addModule(workletURL);
      node = new AudioWorkletNode(ctx, "tp-audio", { numberOfInputs: 1, numberOfOutputs: 1, outputChannelCount: [1] });
      node.connect(ctx.destination);
      if (talk) {
        mic = await navigator.mediaDevices.getUserMedia({ audio: { echoCancellation: true, noiseSuppression: true } });
        ctx.createMediaStreamSource(mic).connect(node);
      }
    } catch (e) {
      stop("audio not available: " + (e && e.message ? e.message : e));
      return;
    }
    node.port.onmessage = (e) => {
      const m = e.data;
      if (m.type === "capture") {
        if (talking && ws && ws.readyState === WebSocket.OPEN) {
          ws.send(m.pcm);
          txFrames++;
          box.dataset.txFrames = String(txFrames);
        }
      } else if (m.type === "levels") {
        box.dataset.rxRms = m.rx.toFixed(4);
        box.dataset.underruns = String(m.underruns);
      }
    };
    ws = new WebSocket(wsURL());
    ws.binaryType = "arraybuffer";
    ws.onopen = () => {
      ws.send(JSON.stringify({ type: "hello", csrf: csrfToken(), talk: talk }));
      setState(talk ? "talking" : "listening");
      describe();
    };
    ws.onmessage = (e) => {
      if (e.data instanceof ArrayBuffer) {
        if (node) node.port.postMessage({ type: "play", pcm: e.data }, [e.data]);
        return;
      }
      let m;
      try { m = JSON.parse(e.data); } catch (err) { return; }
      if (m.type === "state") {
        mode = m.mode || "";
        wsState = m.ws || "";
        describe();
      } else if (m.type === "bye") {
        stop("call ended");
      }
    };
    ws.onclose = (e) => {
      const why = {
        1008: "refused: the page is out of date, reload it",
        1013: "refused: too many audio connections",
        4000: "another browser took over this call's audio",
      }[e.code];
      stop(why || "disconnected (" + e.code + ")");
    };
  }

  listenBtn.addEventListener("click", () => {
    if (ws && !talking) stop(""); else start(false);
  });
  talkBtn.addEventListener("click", () => {
    if (ws && talking) stop(""); else start(true);
  });
  setState("idle");
})();
