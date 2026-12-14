// Video player: custom controls over a <video> element, with timeline preview
// thumbnails and two delivery modes:
//   direct    - the browser plays the original file (seek = set currentTime)
//   transcode - ffmpeg streams fragmented MP4 from a start time (seek = restart
//               the stream at the new time; browsers can't seek within it)
(function () {
  "use strict";
  var player = document.getElementById("player");
  if (!player) return;
  var video = document.getElementById("video");
  var id = player.dataset.id;
  var serverDur = parseFloat(player.dataset.duration) || 0;
  var frames = parseInt(player.dataset.frames, 10) || 0;
  var canTranscode = player.dataset.transcode === "true";
  var mode = player.dataset.mode === "transcode" ? "transcode" : "direct";

  function $(sel) { return player.querySelector(sel); }
  var scrub = $(".scrub"), played = $(".played"), buffered = $(".buffered"), knob = $(".knob");
  var hover = $(".hover"), hoverImg = $(".hover img"), hoverTime = $(".hover .ht");
  var curEl = $(".cur"), durEl = $(".dur");
  var playBtn = $(".play"), muteBtn = $(".mute"), vol = $(".volume"), speed = $(".speed"), fsBtn = $(".fs");
  var modeLabel = document.querySelector(".mode-label"), modeToggle = document.querySelector(".mode-toggle");

  var started = false;   // has a source been loaded?
  var startAt = 0;       // where playback begins before a source is loaded
  var offset = 0;        // transcode mode: media time at which the current stream starts
  var dragging = false, dragT = 0;
  var fellBack = false;
  var loadToken = 0, pendingLoad = false;

  function clamp(v, lo, hi) { return Math.max(lo, Math.min(hi, v)); }

  function duration() {
    if (serverDur > 0) return serverDur;
    var d = video.duration;
    return isFinite(d) ? d : 0;
  }

  function current() {
    if (!started || pendingLoad) return startAt;
    return (mode === "transcode" ? offset : 0) + (video.currentTime || 0);
  }

  function fmt(t) {
    if (!isFinite(t) || t < 0) t = 0;
    t = Math.floor(t);
    var h = Math.floor(t / 3600), m = Math.floor(t / 60) % 60, s = t % 60;
    var ss = (s < 10 ? "0" : "") + s;
    return h > 0 ? h + ":" + (m < 10 ? "0" : "") + m + ":" + ss : m + ":" + ss;
  }

  function play() {
    if (!started) { load(startAt, true); return; }
    var p = video.play();
    if (p && p.catch) p.catch(function () {});
  }

  function togglePlay() {
    if (!started || video.paused || video.ended) play(); else video.pause();
  }

  // load points the <video> at the right source for the current mode, starting at time `at`.
  function load(at, autoplay) {
    started = true;
    loadToken++;
    pendingLoad = false;
    if (autoplay) player.classList.add("waiting");
    if (mode === "direct") {
      offset = 0;
      video.src = "/file/" + id;
      if (at > 0) {
        video.addEventListener("loadedmetadata", function once() {
          video.removeEventListener("loadedmetadata", once);
          video.currentTime = at;
        });
      }
      begin(autoplay);
    } else if (at <= 0) {
      offset = 0;
      video.src = "/stream/" + id;
      begin(autoplay);
    } else {
      // Ask where the stream will really start: when the video is copied rather
      // than re-encoded it can only begin on a keyframe.
      var token = loadToken;
      startAt = at;
      pendingLoad = true;
      var url = "/stream/" + id + "?start=" + at.toFixed(3);
      fetch(url, { method: "HEAD", credentials: "same-origin" }).then(function (r) {
        var s = parseFloat(r.headers.get("X-Stream-Start"));
        return isFinite(s) && s >= 0 ? s : at;
      }, function () { return at; }).then(function (s) {
        if (token !== loadToken) return; // superseded by a later seek
        pendingLoad = false;
        offset = s;
        video.src = "/stream/" + id + "?start=" + s.toFixed(3);
        begin(autoplay);
      });
    }
    updateMode();
    render();
  }

  function begin(autoplay) {
    video.playbackRate = video.defaultPlaybackRate;
    if (autoplay) {
      var p = video.play();
      if (p && p.catch) p.catch(function () {});
    }
  }

  function seek(t) {
    var d = duration();
    t = d > 0 ? clamp(t, 0, Math.max(0, d - 0.25)) : Math.max(0, t);
    if (!started) {
      startAt = t;
      if (mode === "direct") load(t, false);
    } else if (mode === "direct") {
      video.currentTime = t;
    } else {
      load(t, !video.paused);
    }
    render();
  }

  function render() {
    var d = duration();
    var t = dragging ? dragT : current();
    var pct = d > 0 ? clamp(t / d, 0, 1) * 100 : 0;
    played.style.width = pct + "%";
    knob.style.left = pct + "%";
    curEl.textContent = fmt(t);
    if (d > 0) durEl.textContent = fmt(d);
    scrub.setAttribute("aria-valuemax", Math.round(d));
    scrub.setAttribute("aria-valuenow", Math.round(t));
    scrub.setAttribute("aria-valuetext", fmt(t) + " of " + fmt(d));

    var end = 0, start = 0;
    var vt = video.currentTime || 0;
    for (var i = 0; i < video.buffered.length; i++) {
      if (vt >= video.buffered.start(i) - 0.5 && vt <= video.buffered.end(i) + 0.5) {
        start = video.buffered.start(i);
        end = video.buffered.end(i);
      }
    }
    if (started && d > 0 && end > 0) {
      var base = mode === "transcode" ? offset : 0;
      buffered.style.left = clamp((base + start) / d, 0, 1) * 100 + "%";
      buffered.style.width = clamp((end - start) / d, 0, 1) * 100 + "%";
    } else {
      buffered.style.width = "0";
    }
  }

  function updateMode() {
    if (modeLabel) {
      modeLabel.textContent = mode === "direct" ? "Playing the original file." : "Transcoding with ffmpeg.";
      if (fellBack) modeLabel.textContent += " (The browser couldn't play the original.)";
    }
    if (modeToggle) modeToggle.textContent = mode === "direct" ? "Transcode instead" : "Try the original file";
  }

  function switchMode(newMode, auto) {
    if (newMode === mode) return;
    var t = current(), wasPlaying = auto || (started && !video.paused);
    mode = newMode;
    if (started) load(t, wasPlaying); else updateMode();
  }

  // --- Timeline previews: one request in flight at a time, always for the latest position.
  var wantIdx = -1, shownIdx = -1, loading = false, loader = new Image();
  hoverImg.hidden = true;
  function requestFrame() {
    if (loading || wantIdx < 0 || wantIdx === shownIdx) return;
    loading = true;
    var idx = wantIdx;
    loader.onload = function () {
      loading = false;
      shownIdx = idx;
      hoverImg.src = loader.src;
      hoverImg.hidden = false;
      requestFrame();
    };
    loader.onerror = function () {
      loading = false;
      shownIdx = idx;
      requestFrame();
    };
    loader.src = "/preview/" + id + "/" + idx;
  }

  function fraction(e) {
    var r = scrub.getBoundingClientRect();
    return r.width > 0 ? clamp((e.clientX - r.left) / r.width, 0, 1) : 0;
  }

  function showHover(f) {
    var d = duration();
    hoverTime.textContent = fmt(f * d);
    var w = scrub.clientWidth, half = (hover.offsetWidth || 0) / 2;
    hover.style.left = clamp(f * w, half, Math.max(half, w - half)) + "px";
    if (frames > 0 && d > 0) {
      wantIdx = Math.min(frames - 1, Math.floor(f * frames));
      requestFrame();
    }
  }

  scrub.addEventListener("pointermove", function (e) {
    var f = fraction(e);
    showHover(f);
    if (dragging) {
      dragT = f * duration();
      if (mode === "direct" && started) video.currentTime = dragT;
      render();
    }
  });
  scrub.addEventListener("pointerdown", function (e) {
    if (e.button !== 0) return;
    dragging = true;
    scrub.classList.add("dragging");
    scrub.setPointerCapture(e.pointerId);
    dragT = fraction(e) * duration();
    showHover(fraction(e));
    render();
  });
  function endDrag(e) {
    if (!dragging) return;
    dragging = false;
    scrub.classList.remove("dragging");
    seek(fraction(e) * duration());
  }
  scrub.addEventListener("pointerup", endDrag);
  scrub.addEventListener("pointercancel", function () { dragging = false; scrub.classList.remove("dragging"); render(); });

  // --- Buttons
  playBtn.addEventListener("click", togglePlay);
  video.addEventListener("click", togglePlay);
  video.addEventListener("dblclick", toggleFullscreen);
  $(".back10").addEventListener("click", function () { seek(current() - 10); });
  $(".fwd10").addEventListener("click", function () { seek(current() + 10); });
  muteBtn.addEventListener("click", function () { video.muted = !video.muted; });
  vol.addEventListener("input", function () {
    video.volume = parseFloat(vol.value);
    video.muted = video.volume === 0;
  });
  speed.addEventListener("change", function () {
    video.defaultPlaybackRate = video.playbackRate = parseFloat(speed.value);
  });
  fsBtn.addEventListener("click", toggleFullscreen);
  if (modeToggle) {
    modeToggle.addEventListener("click", function () {
      switchMode(mode === "direct" ? "transcode" : "direct", false);
    });
  }

  function toggleFullscreen() {
    if (document.fullscreenElement) document.exitFullscreen();
    else if (player.requestFullscreen) player.requestFullscreen();
    else if (video.webkitEnterFullscreen) video.webkitEnterFullscreen(); // iOS Safari
  }

  // --- Video events
  video.addEventListener("play", function () { player.classList.add("playing"); playBtn.setAttribute("aria-label", "Pause"); });
  video.addEventListener("pause", function () { player.classList.remove("playing"); playBtn.setAttribute("aria-label", "Play"); });
  video.addEventListener("ended", function () { player.classList.remove("playing"); });
  video.addEventListener("waiting", function () { player.classList.add("waiting"); });
  video.addEventListener("seeking", function () { player.classList.add("waiting"); });
  ["playing", "canplay", "seeked", "pause", "error"].forEach(function (ev) {
    video.addEventListener(ev, function () { player.classList.remove("waiting"); });
  });
  ["timeupdate", "progress", "durationchange", "seeked"].forEach(function (ev) {
    video.addEventListener(ev, function () {
      if (!dragging) render();
    });
  });
  video.addEventListener("volumechange", function () {
    player.classList.toggle("muted", video.muted || video.volume === 0);
    vol.value = video.muted ? 0 : video.volume;
    try { localStorage.setItem("gg-volume", video.volume); localStorage.setItem("gg-muted", video.muted ? "1" : ""); } catch (e) {}
  });
  // The browser can't decode the original: fall back to transcoding.
  video.addEventListener("error", function () {
    if (mode === "direct" && canTranscode && !fellBack) {
      fellBack = true;
      switchMode("transcode", true);
    } else if (modeLabel) {
      modeLabel.textContent = "This video couldn't be played.";
    }
  });
  // Audio plays but the video track can't be decoded (e.g. HEVC in some browsers).
  video.addEventListener("loadedmetadata", function () {
    if (mode === "direct" && canTranscode && !fellBack && video.videoWidth === 0 && parseInt(player.dataset.width, 10) > 0) {
      fellBack = true;
      switchMode("transcode", !video.paused);
    }
  });

  // --- Auto-hide controls while playing
  var idleTimer = 0;
  function wake() {
    player.classList.remove("idle");
    clearTimeout(idleTimer);
    idleTimer = setTimeout(function () { if (!dragging) player.classList.add("idle"); }, 2500);
  }
  player.addEventListener("pointermove", wake);
  player.addEventListener("pointerdown", wake);
  player.addEventListener("pointerleave", function () { if (!video.paused) player.classList.add("idle"); });

  // --- Keyboard
  document.addEventListener("keydown", function (e) {
    if (e.altKey || e.ctrlKey || e.metaKey || e.shiftKey) return;
    var t = e.target;
    if (t && (t.tagName === "INPUT" || t.tagName === "SELECT" || t.tagName === "TEXTAREA" ||
        (t.tagName === "BUTTON" && (e.key === " " || e.key === "Enter")))) return;
    var handled = true;
    switch (e.key) {
      case " ": case "k": togglePlay(); break;
      case "ArrowLeft": seek(current() - 5); break;
      case "ArrowRight": seek(current() + 5); break;
      case "j": seek(current() - 10); break;
      case "l": seek(current() + 10); break;
      case "ArrowUp": video.muted = false; video.volume = clamp(video.volume + 0.1, 0, 1); break;
      case "ArrowDown": video.volume = clamp(video.volume - 0.1, 0, 1); break;
      case "Home": seek(0); break;
      case "End": seek(duration()); break;
      case "f": toggleFullscreen(); break;
      case "m": video.muted = !video.muted; break;
      default:
        if (e.key >= "0" && e.key <= "9") seek(duration() * parseInt(e.key, 10) / 10);
        else handled = false;
    }
    if (handled) { e.preventDefault(); wake(); }
  });

  // --- Start
  try {
    var savedVol = parseFloat(localStorage.getItem("gg-volume"));
    if (savedVol >= 0 && savedVol <= 1) video.volume = savedVol;
    video.muted = localStorage.getItem("gg-muted") === "1";
  } catch (e) {}
  player.classList.toggle("muted", video.muted || video.volume === 0);
  vol.value = video.muted ? 0 : video.volume;
  updateMode();
  // Direct files only fetch their metadata until played; transcoding waits for
  // Play so browsing past a video doesn't start ffmpeg.
  if (mode === "direct") load(0, false);
  player.classList.remove("waiting");
  render();
})();
