'use strict';
// Desktop bridge: exposes the native libVLC surface to the existing
// NativeVideoController over the local HTTP API and server-sent events.
(() => {
  if (new URLSearchParams(location.search).get('shell') !== 'desktop') return;
  let token = '';
  let boundsSeq = Date.now();
  async function auth() {
    if (token) return token;
    if (window.__yingshiToken) return (token = window.__yingshiToken);
    const data = await (await fetch('/api/config')).json();
    token = data.token || '';
    return token;
  }
  async function call(name, body) {
    const response = await fetch('/api/native/' + name, {
      method: 'POST',
      headers: { 'Content-Type': 'application/json', 'X-TVBox-Token': await auth() },
      body: JSON.stringify(body || {})
    });
    const data = await response.json().catch(() => ({}));
    if (!response.ok) throw Error(data.error || ('HTTP ' + response.status));
    return data;
  }
  const player = Object.freeze({
    waitForFullscreenEvent: false,
    browserRetryOnBlackScreen: true,
    // Win32 video child windows intercept mouse movement above the web view.
    canHideControls: !/Windows/.test(navigator.userAgent),
    clipsToParent: true,
    available: () => call('available'),
    load: value => call('load', value),
    stop: () => call('stop'),
    audio: (session, action, value) => call('audio', { session, action, value }),
    control: (action, value, session, seekSeq) => call('control', { action, value, session, seekSeq }),
    bounds: value => call('bounds', { ...value, ratio: window.devicePixelRatio || 1, seq: ++boundsSeq }),
    fullscreen: active => call('fullscreen', { active }),
    subscribe: callback => {
      let source = null;
      let closed = false;
      auth().then(value => {
        if (closed) return;
        source = new EventSource('/api/native/events?token=' + encodeURIComponent(value));
        source.onmessage = event => {
          try { callback(JSON.parse(event.data)); } catch {}
        };
      });
      return () => { closed = true; source?.close(); };
    }
  });
  Object.defineProperty(window, 'desktopApp', {
    value: Object.freeze({
      player,
      updates: Object.freeze({
        status: () => call('updates/status'),
        check: () => call('updates/check'),
        install: () => call('updates/install')
      }),
      setFullscreen: active => player.fullscreen(active),
      quit: async () => {
        await fetch('/api/quit', {
          method: 'POST',
          headers: { 'Content-Type': 'application/json', 'X-TVBox-Token': await auth() },
          body: '{}'
        }).catch(() => {});
      }
    })
  });
})();
