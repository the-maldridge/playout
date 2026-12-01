// shell.js: the player's page. It shows one state at a time and switches
// between states without a white or black flash. No libraries, no build step.
//
// The Go player drives it through window.__player (called with Eval), and
// it talks back with fetch() to the player's loopback server, under the
// per-run token path the page was loaded from:
//
//   POST hello   the page has loaded; the player answers with setClock and
//                apply
//   POST event   {type: "ready"|"slide"|"shown"|"error", ...}
//
// Every state is rendered as a scene: a full-screen layer built hidden,
// loaded until its first frame can be drawn, then faded in over the scene
// on screen, which is removed once covered. Building before showing is what
// keeps loading states off the screen, and covering rather than
// cross-dissolving through black is what keeps transitions flash-free.
//
//   playlist  two slots that take turns; the next item is preloaded into
//             the idle slot and fades in over the current one at its time
//   page      a sandboxed iframe, shown after its load event
//   blank     black, or an image shown contained
(function () {
  'use strict';

  var position = window.PlayoutPosition;
  var base = location.pathname.replace(/shell\/[^/]*$/, ''); // "/t/<token>/"
  var stage = document.getElementById('stage');

  var offsetMS = 0; // server time = Date.now() + offsetMS
  function now() {
    return Date.now() + offsetMS;
  }

  // --- talking to the player ---

  function post(path, body) {
    return fetch(base + path, {
      method: 'POST',
      headers: { 'Content-Type': 'application/json' },
      body: JSON.stringify(body || {}),
      keepalive: true
    }).catch(function () {});
  }

  function event(type, fields) {
    var body = fields || {};
    body.type = type;
    body.at_ms = now();
    post('event', body);
  }

  function error(message) {
    event('error', { message: String(message) });
  }

  // failed reports that a state could not be shown; the player falls back
  // from it (to the content an intervention covers, or the fallback).
  function failed(state, message) {
    event('failed', { version: state.version, layer: state.layer, message: String(message) });
  }

  // --- comparing states ---

  // stable renders a value as JSON with sorted keys, so two states compare
  // equal however their fields were ordered.
  function stable(v) {
    if (v === null || typeof v !== 'object') {
      return JSON.stringify(v === undefined ? null : v);
    }
    if (Array.isArray(v)) {
      return '[' + v.map(stable).join(',') + ']';
    }
    return '{' + Object.keys(v).sort().filter(function (k) {
      return v[k] !== undefined && v[k] !== null;
    }).map(function (k) {
      return JSON.stringify(k) + ':' + stable(v[k]);
    }).join(',') + '}';
  }

  // visible is what a state puts on screen. Two states with the same
  // visible key are the same scene: re-applying one is a no-op, whatever
  // else differs (version, fade, the content an intervention covers).
  function visible(state) {
    switch (state.mode) {
      case 'playlist':
        return stable({ mode: 'playlist', playlist: state.playlist });
      case 'page':
        return stable({ mode: 'page', page: state.page });
      default:
        return stable({ mode: 'blank', blank_asset: state.blank_asset || null });
    }
  }

  function fadeOf(state) {
    return state.fade_ms > 0 ? state.fade_ms : 600;
  }

  // --- media ---

  function mediaURL(asset) {
    return base + 'media/' + asset.id + '.' + asset.ext;
  }

  // withTimeout resolves to the promise's value, or to fallback after ms.
  function withTimeout(promise, ms, fallback) {
    return new Promise(function (resolve) {
      var t = setTimeout(function () { resolve(fallback); }, ms);
      promise.then(function (v) { clearTimeout(t); resolve(v); });
    });
  }

  // --- fade reports ---

  var loading = 0; // media loads in flight

  // describeMedia names the media in el: each image or video as its
  // asset ID's first 8 characters and its natural size, a page, or black.
  function describeMedia(el) {
    var out = [];
    var media = el.querySelectorAll('img, video, iframe');
    for (var i = 0; i < media.length; i++) {
      var m = media[i];
      if (m.tagName === 'IFRAME') {
        out.push('page');
        continue;
      }
      var name = (m.currentSrc || m.src || '').split('/').pop().slice(0, 8);
      var w = m.tagName === 'VIDEO' ? m.videoWidth : m.naturalWidth;
      var h = m.tagName === 'VIDEO' ? m.videoHeight : m.naturalHeight;
      out.push(name + ':' + w + 'x' + h);
    }
    return out.length ? out.join(',') : 'black';
  }

  // watchFade counts the frames the page is given while el fades in over
  // fade ms, and reports them in a "fade" event the player logs: how many
  // there were, how long until the first, the longest gap and where in the
  // fade it fell, and whether media were loading meanwhile. A fade that
  // jumps on a slow display shows up as few frames and a long gap.
  function watchFade(what, fade, el, primedMS) {
    var start = performance.now();
    var times = [];
    var busy = loading;
    function frame() {
      var t = performance.now();
      times.push(t);
      busy = Math.max(busy, loading);
      if (t - start < fade) {
        requestAnimationFrame(frame);
        return;
      }
      var gap = 0;
      var at = 0;
      var prev = start;
      for (var i = 0; i < times.length; i++) {
        if (times[i] - prev > gap) {
          gap = times[i] - prev;
          at = prev - start;
        }
        prev = times[i];
      }
      event('fade', {
        message: what + ' primed=' + Math.round(primedMS) + 'ms fade=' + fade + 'ms frames=' + times.length +
          ' expected=' + Math.round(fade / (1000 / 60)) +
          ' first=' + Math.round(times[0] - start) + 'ms' +
          ' max_gap=' + Math.round(gap) + 'ms at=' + Math.round(at) + 'ms' +
          ' loading=' + busy + ' media=' + describeMedia(el) +
          ' screen=' + window.innerWidth + 'x' + window.innerHeight + '@' + window.devicePixelRatio
      });
    }
    requestAnimationFrame(frame);
  }

  // --- fading in ---

  // primed is the opacity a layer is drawn at before its fade: too faint
  // to see, but not below the 0.01 WebKit's compositor skips as invisible.
  var primed = '0.012';
  // primeMaxMS bounds the wait for frames, which stop while the window is
  // hidden.
  var primeMaxMS = 1500;

  // fadeIn brings el to the top at z and fades it in over fade ms, or at
  // once if fade is 0, then calls then(primedMS). If alive is given and
  // returns false once priming is over, the fade is dropped: el is hidden
  // again and then(null) is called. WebKit draws a layer's
  // content only once it is visible, and on a slow display (a Chromebit)
  // drawing an image the first time stalls the page for 100–300 ms, or a
  // second for a camera photo: started at once, the fade jumps or is lost
  // (NOTES, "Fades and large images"). So el is first shown at primed
  // opacity for two frames, and the drawing happens then, unseen.
  function fadeIn(el, z, fade, then, alive) {
    el.style.transition = 'none';
    el.style.zIndex = String(z);
    if (!fade) {
      el.style.opacity = '1';
      then(0);
      return;
    }
    el.style.opacity = primed;
    var start = performance.now();
    var done = false;
    function go() {
      if (done) {
        return;
      }
      done = true;
      if (alive && !alive()) {
        el.style.opacity = '0';
        then(null);
        return;
      }
      el.style.transition = 'opacity ' + fade + 'ms linear';
      el.style.opacity = '1';
      then(performance.now() - start);
    }
    // The first callback runs before the frame that draws el; the second
    // after it.
    requestAnimationFrame(function () { requestAnimationFrame(go); });
    setTimeout(go, primeMaxMS);
  }

  var loadTimeoutMS = 15000;
  // A page that has not loaded by then fails, and the player falls back
  // from it; with the player's page check (PageTimeout, also 8 s) and the
  // controller's prepare wait, a failing page is left within ~10 s.
  var pageTimeoutMS = 8000;

  // loadMedia builds an <img> or a muted, looping <video> for an asset and
  // resolves to {el, ok} once its first frame can be drawn, or it failed.
  function loadMedia(asset, fit) {
    var el;
    var p;
    if (asset.kind === 'video') {
      el = document.createElement('video');
      el.muted = true;
      el.defaultMuted = true;
      el.playsInline = true;
      el.setAttribute('playsinline', '');
      el.setAttribute('muted', '');
      el.loop = true; // an item longer than its video loops it
      el.preload = 'auto';
      p = new Promise(function (resolve) {
        el.addEventListener('loadeddata', function () { resolve(true); }, { once: true });
        el.addEventListener('error', function () { resolve(false); }, { once: true });
      });
      el.src = mediaURL(asset);
      el.load();
    } else {
      el = new Image();
      el.decoding = 'async';
      el.src = mediaURL(asset);
      p = el.decode().then(function () { return true; }, function () { return false; });
    }
    el.className = 'media';
    el.style.objectFit = fit === 'contain' ? 'contain' : 'cover';
    loading++;
    return withTimeout(p, loadTimeoutMS, false).then(function (ok) {
      loading--;
      if (!ok) {
        error('cannot load ' + asset.kind + ' ' + asset.id + '.' + asset.ext);
      }
      return { el: el, ok: ok };
    });
  }

  function startVideo(el, offsetMS) {
    if (el.tagName !== 'VIDEO') {
      return;
    }
    var d = el.duration;
    if (isFinite(d) && d > 0) {
      el.currentTime = (offsetMS / 1000) % d;
    }
    var p = el.play();
    if (p && p.catch) {
      p.catch(function (e) { error('video will not play: ' + e); });
    }
  }

  function stopVideo(el) {
    if (el && el.tagName === 'VIDEO') {
      el.pause();
    }
  }

  // --- scenes ---

  function layer(cls) {
    var el = document.createElement('div');
    el.className = cls;
    return el;
  }

  // PlaylistScene plays a playlist on the shared clock.
  function PlaylistScene(state) {
    this.state = state;
    this.pl = state.playlist;
    this.fade = fadeOf(state);
    this.el = layer('scene');
    this.assets = {};
    var assets = this.pl.assets || [];
    for (var i = 0; i < assets.length; i++) {
      this.assets[assets[i].id] = assets[i];
    }
    this.slots = [this.newSlot(), this.newSlot()];
    this.active = -1; // index into slots of the one on screen
    this.shown = -1; // playlist index on screen
    this.timer = 0;
    this.z = 0;
    this.stopped = false;
    this.held = false; // replaced: no more slide changes
  }

  PlaylistScene.prototype.newSlot = function () {
    var s = { el: layer('slot'), idx: -1, load: null, media: null, ok: false };
    this.el.appendChild(s.el);
    return s;
  };

  // fill loads item idx into slot s, replacing what it held.
  PlaylistScene.prototype.fill = function (s, idx) {
    var item = this.pl.items[idx];
    var asset = this.assets[item.asset_id];
    if (s.media) {
      stopVideo(s.media);
      s.el.removeChild(s.media);
      s.media = null;
    }
    s.idx = idx;
    s.ok = false;
    if (!asset) {
      error('item ' + idx + ' asset ' + item.asset_id + ' is not in the manifest');
      s.load = Promise.resolve(s);
      return s.load;
    }
    var self = this;
    s.load = loadMedia(asset, item.fit).then(function (m) {
      if (s.idx !== idx || self.stopped) {
        return s; // refilled or stopped meanwhile
      }
      s.media = m.el;
      s.ok = m.ok;
      s.el.appendChild(m.el);
      return s;
    });
    return s.load;
  };

  PlaylistScene.prototype.next = function (idx) {
    var items = this.pl.items;
    for (var n = 1; n <= items.length; n++) {
      var j = (idx + n) % items.length;
      if (items[j].dur_ms > 0) {
        return j;
      }
    }
    return idx;
  };

  // load preloads the item that is on screen now and the one after it.
  PlaylistScene.prototype.load = function () {
    var p = position(this.pl, now());
    var first = this.fill(this.slots[0], p.idx);
    var nxt = this.next(p.idx);
    if (nxt !== p.idx) {
      this.fill(this.slots[1], nxt);
    }
    return first.then(function () {});
  };

  PlaylistScene.prototype.start = function () {
    this.tick();
  };

  PlaylistScene.prototype.slotFor = function (idx) {
    for (var i = 0; i < this.slots.length; i++) {
      if (this.slots[i].idx === idx && i !== this.active) {
        return i;
      }
    }
    return -1;
  };

  PlaylistScene.prototype.tick = function () {
    if (this.stopped || this.held) {
      return;
    }
    var self = this;
    var p = position(this.pl, now());
    if (p.idx !== this.shown) {
      this.show(p.idx, p.offset);
    }
    var item = this.pl.items[p.idx];
    var left = item ? item.dur_ms - p.offset : 1000;
    // Wake at the boundary, and at least once a second so a clock change
    // is followed.
    this.timer = setTimeout(function () { self.tick(); }, Math.max(10, Math.min(left, 1000)));
  };

  // show brings item idx on screen, offset ms into it.
  PlaylistScene.prototype.show = function (idx, offset) {
    var self = this;
    this.shown = idx;
    var i = this.slotFor(idx);
    if (i < 0) {
      // Not preloaded (a clock jump, or a single slot in use): load into
      // the idle slot. The current item stays up until it is ready.
      i = this.active === 0 ? 1 : 0;
      this.fill(this.slots[i], idx);
    }
    var s = this.slots[i];
    s.load.then(function () {
      if (self.stopped || s.idx !== idx || self.shown !== idx) {
        return;
      }
      if (!s.ok && self.active >= 0) {
        return; // a media error: keep what is showing, keep the schedule
      }
      var first = self.active < 0;
      var old = first ? null : self.slots[self.active];
      var was = self.active;
      // Start a video where the schedule is now, which is later than when
      // show was called if it had to load.
      var pos = position(self.pl, now());
      startVideo(s.media, pos.idx === idx ? pos.offset : offset);
      fadeIn(s.el, ++self.z, first ? 0 : self.fade, function (primedMS) {
        if (primedMS === null) {
          // Dropped (held): what was up stays up, and a resume shows
          // this item again.
          stopVideo(s.media);
          if (self.shown === idx) {
            self.shown = was >= 0 ? self.slots[was].idx : -1;
          }
          return;
        }
        if (self.stopped || self.active !== was) {
          return; // another item was shown meanwhile
        }
        self.active = i;
        event('slide', { idx: idx, version: self.state.version });
        if (!first) {
          watchFade('slide ' + idx, self.fade, s.el, primedMS);
        }
        setTimeout(function () {
          if (self.stopped || self.active !== i) {
            return;
          }
          if (old) {
            // Covered now: hide it and preload the item after this one.
            old.el.style.transition = 'none';
            old.el.style.opacity = '0';
            stopVideo(old.media);
          }
          var nxt = self.next(idx);
          if (nxt !== idx) {
            var idle = self.slots[i === 0 ? 1 : 0];
            if (idle.idx !== nxt) {
              self.fill(idle, nxt);
            }
          }
        }, first ? 0 : self.fade + 50);
      }, function () {
        return !self.stopped && !self.held;
      });
    });
  };

  // hold stops the schedule while a scene to replace this one loads and
  // fades in, leaving what is on screen (and its video) running. A slide
  // change then would stall alongside the new scene's loading and first
  // draw, and jump; a slide change still priming is dropped.
  PlaylistScene.prototype.hold = function () {
    this.held = true;
    clearTimeout(this.timer);
  };

  // resume restarts the schedule after a hold, if nothing replaced the
  // scene after all: the next tick shows the item due.
  PlaylistScene.prototype.resume = function () {
    if (!this.held || this.stopped) {
      return;
    }
    this.held = false;
    this.tick();
  };

  PlaylistScene.prototype.stop = function () {
    this.stopped = true;
    clearTimeout(this.timer);
    for (var i = 0; i < this.slots.length; i++) {
      stopVideo(this.slots[i].media);
    }
  };

  // PageScene shows a web page in a sandboxed iframe: scripts and forms
  // work, but it cannot navigate the shell away (no allow-top-navigation)
  // or open windows, and it never learns the shell's URL (no referrer).
  function PageScene(state) {
    this.state = state;
    this.el = layer('scene');
    this.frame = document.createElement('iframe');
    this.frame.setAttribute('sandbox', 'allow-scripts allow-same-origin allow-forms');
    this.frame.setAttribute('referrerpolicy', 'no-referrer');
    this.frame.setAttribute('allow', 'autoplay');
    this.el.appendChild(this.frame);
  }

  PageScene.prototype.load = function () {
    var f = this.frame;
    var url = this.state.page.url;
    var p = new Promise(function (resolve) {
      f.addEventListener('load', function () { resolve(true); }, { once: true });
    });
    f.src = url;
    // Resolves to why the page cannot be shown, or null. Only a page that
    // never loads is caught here: a frame's load event fires for error
    // pages and refused frames too, which the player checks before.
    return withTimeout(p, pageTimeoutMS, false).then(function (ok) {
      return ok ? null : 'the page did not load within ' + pageTimeoutMS / 1000 + 's';
    });
  };

  PageScene.prototype.start = function () {};
  PageScene.prototype.stop = function () {};
  PageScene.prototype.hold = function () {};
  PageScene.prototype.resume = function () {};

  // BlankScene is black, or an image shown whole on black.
  function BlankScene(state) {
    this.state = state;
    this.el = layer('scene');
  }

  BlankScene.prototype.load = function () {
    var a = this.state.blank_asset;
    if (!a) {
      return Promise.resolve();
    }
    var el = this.el;
    return loadMedia(a, 'contain').then(function (m) {
      if (m.ok) {
        el.appendChild(m.el);
      }
    });
  };

  BlankScene.prototype.start = function () {};
  BlankScene.prototype.stop = function () {};
  BlankScene.prototype.hold = function () {};
  BlankScene.prototype.resume = function () {};

  function build(state) {
    switch (state.mode) {
      case 'playlist':
        if (state.playlist && state.playlist.items && state.playlist.items.length) {
          return new PlaylistScene(state);
        }
        error('playlist state without items; showing black');
        return new BlankScene({ mode: 'blank', fade_ms: state.fade_ms });
      case 'page':
        if (state.page && state.page.url) {
          return new PageScene(state);
        }
        error('page state without a URL; showing black');
        return new BlankScene({ mode: 'blank', fade_ms: state.fade_ms });
      case 'blank':
        return new BlankScene(state);
      default:
        error('unknown mode ' + state.mode + '; showing black');
        return new BlankScene({ mode: 'blank', fade_ms: state.fade_ms });
    }
  }

  // --- what is on screen ---

  var z = 0;
  var onScreen = null; // {scene, key}
  var pending = null; // {scene, key}: an apply loading
  var prepared = {}; // id -> {scene, key, loaded}

  // newScene builds a scene for state and starts loading it, hidden on top
  // of the stage.
  // holdMaxMS is how long a scene waiting to be shown holds the one on
  // screen (see hold). Longer than a prepare waits for its commit (the
  // hub's ready timeout and lead), so a prepare that is never committed
  // does not freeze the screen.
  var holdMaxMS = 15000;

  // newScene builds a scene for state and starts loading it, hidden on top
  // of the stage, and holds the scene on screen until it is shown or
  // dropped.
  function newScene(state, key) {
    var s = build(state);
    s.el.style.opacity = '0';
    s.el.style.zIndex = '0';
    stage.appendChild(s.el);
    if (onScreen) {
      onScreen.scene.hold();
    }
    setTimeout(settle, holdMaxMS + 10);
    return { scene: s, key: key, state: state, loaded: s.load(), born: performance.now() };
  }

  function discard(entry) {
    if (!entry || !entry.scene || (onScreen && entry.scene === onScreen.scene)) {
      return;
    }
    entry.scene.stop();
    if (entry.scene.el.parentNode) {
      stage.removeChild(entry.scene.el);
    }
    settle();
  }

  // settle resumes the scene on screen once no scene younger than
  // holdMaxMS is waiting to replace it. It runs after the current call,
  // which may be about to start another scene.
  function settle() {
    setTimeout(function () {
      if (!onScreen) {
        return;
      }
      var waiting = [pending];
      Object.keys(prepared).forEach(function (id) { waiting.push(prepared[id]); });
      var t = performance.now();
      for (var i = 0; i < waiting.length; i++) {
        var e = waiting[i];
        if (e && e.scene && e !== onScreen && t - e.born < holdMaxMS) {
          return;
        }
      }
      onScreen.scene.resume();
    }, 0);
  }

  // reveal fades a loaded scene in over everything, then removes the
  // scenes it covers.
  function reveal(entry) {
    var s = entry.scene;
    var fade = fadeOf(entry.state);
    var first = onScreen === null;
    var old = onScreen;
    onScreen = entry;
    if (old) {
      old.scene.hold();
    }
    s.start();
    fadeIn(s.el, ++z, first ? 0 : fade, function (primedMS) {
      event('shown', { mode: entry.state.mode, version: entry.state.version });
      if (!first) {
        watchFade('scene ' + entry.state.mode, fade, s.el, primedMS);
      }
      setTimeout(function () {
        if (old && old !== onScreen) {
          old.scene.stop();
          if (old.scene.el.parentNode) {
            stage.removeChild(old.scene.el);
          }
        }
      }, first ? 0 : fade + 100);
    });
  }

  // accept checks a state is an object. Which states to show, and in what
  // order, is the Go player's decision (DESIGN 6.2); the shell shows the
  // last one it is given, even if its version is lower (a state file
  // edited by hand).
  function accept(state) {
    return !!state && typeof state === 'object';
  }

  // apply shows state as soon as it is loaded, keeping the current scene up
  // until then. The same visible state again is a no-op.
  function apply(state) {
    if (!accept(state)) {
      return;
    }
    // A plain state supersedes any switch in flight.
    Object.keys(prepared).forEach(function (id) {
      discard(prepared[id]);
      delete prepared[id];
    });
    var key = visible(state);
    if (onScreen && onScreen.key === key) {
      discard(pending);
      pending = null;
      onScreen.state = state;
      return;
    }
    if (pending && pending.key === key) {
      pending.state = state;
      return;
    }
    discard(pending);
    var entry = newScene(state, key);
    pending = entry;
    entry.loaded.then(function (err) {
      if (pending !== entry) {
        return;
      }
      pending = null;
      if (err) {
        // Keep what is on screen; the player decides what comes instead.
        discard(entry);
        failed(entry.state, err);
        return;
      }
      reveal(entry);
    });
  }

  // prepare loads state hidden and reports ready; commit shows it.
  function prepare(id, state) {
    if (!accept(state)) {
      return;
    }
    var key = visible(state);
    var entry;
    if (onScreen && onScreen.key === key) {
      entry = { same: true, state: state, loaded: Promise.resolve() };
    } else {
      entry = newScene(state, key);
    }
    prepared[id] = entry;
    entry.loaded.then(function (err) {
      if (prepared[id] !== entry) {
        return;
      }
      if (err) {
        // No ready: the controller sends the state plainly instead, and
        // apply reports the failure if it happens again.
        delete prepared[id];
        discard(entry);
        error('prepare ' + id + ': ' + err);
        return;
      }
      event('ready', { id: id });
    });
  }

  function commit(id, atMS) {
    var entry = prepared[id];
    if (!entry) {
      return;
    }
    delete prepared[id];
    var wait = Math.max(0, atMS - now());
    setTimeout(function () {
      entry.loaded.then(function () {
        if (entry.same) {
          if (onScreen) {
            onScreen.state = entry.state;
          }
          return;
        }
        discard(pending);
        pending = null;
        reveal(entry);
      });
    }, wait);
  }

  function setClock(ms) {
    offsetMS = Number(ms) || 0;
  }

  window.__player = {
    apply: apply,
    prepare: prepare,
    commit: commit,
    setClock: setClock,
    now: now,
    // For debugging in the inspector.
    debug: function () {
      return { offsetMS: offsetMS, onScreen: onScreen && onScreen.state, pending: !!pending, prepared: Object.keys(prepared) };
    }
  };

  window.addEventListener('error', function (e) {
    error('shell: ' + (e.message || e));
  });

  post('hello', { user_agent: navigator.userAgent });
})();
