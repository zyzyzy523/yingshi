'use strict';

// Keep one MediaElementSource for the lifetime of the video element. Only
// create it on an explicit channel change, while we have a user gesture.
class BrowserAudioOutput {
  constructor(video) {
    this.video = video;
    this.channel = 1;
    this.selection = 0;
    video.addEventListener('play', () => this.context?.resume().catch(() => {}));
  }

  async select(channel) {
    const selection = ++this.selection;
    if (!this.context && channel === 1) return;
    if (!this.context) {
      const Context = window.AudioContext || window.webkitAudioContext;
      const context = new Context();
      try {
        this.source = context.createMediaElementSource(this.video);
        this.source.connect(context.destination);
        this.context = context;
      } catch (error) {
        context.close();
        throw error;
      }
    }
    const context = this.context;
    if (channel !== 1 && context.state !== 'running') await context.resume();
    if (selection !== this.selection) return;
    this.source.disconnect();
    this.splitter?.disconnect();
    this.merger?.disconnect();
    this.mix?.disconnect();
    if (channel === 1) {
      this.source.connect(context.destination);
    } else {
      // Mix to stereo before splitting so mono sources feed both sides.
      this.mix = context.createGain();
      this.mix.channelCountMode = 'explicit';
      this.mix.channelCount = 2;
      this.splitter = context.createChannelSplitter(2);
      this.merger = context.createChannelMerger(2);
      this.source.connect(this.mix).connect(this.splitter);
      const input = channel === 3 ? 0 : 1;
      this.splitter.connect(this.merger, input, 0);
      this.splitter.connect(this.merger, input, 1);
      this.merger.connect(context.destination);
    }
    this.channel = channel;
  }
}

class AudioSettings {
  constructor(video, current) {
    this.video = video;
    this.current = current;
    this.output = new BrowserAudioOutput(video);
    this.dialog = document.getElementById('playbackSettingsDialog');
    this.track = document.getElementById('audioTrack');
    this.channel = document.getElementById('audioChannel');
    this.notice = document.getElementById('audioNotice');
    this.track.onchange = () => this.update('track', Number(this.track.value));
    this.channel.onchange = () => this.update('channel', Number(this.channel.value));
    this.serial = 0;
    this.dialog.addEventListener('close', () => this.cancel());
  }

  cancel() {
    this.serial++;
    clearTimeout(this.retry);
  }

  reset() {
    this.cancel();
    this.output.select(1).catch(() => {});
    this.track.disabled = this.channel.disabled = true;
    this.track.replaceChildren(new Option('默认音轨', ''));
    this.channel.value = '1';
    this.notice.textContent = '播放视频后可选择音轨和声道。';
  }

  browserTracks({hls, dash}) {
    if (hls?.audioTracks.length) {
      return {tracks:hls.audioTracks, selected:hls.audioTrack,
        select:index => { hls.audioTrack = index; }};
    }
    if (dash) {
      const tracks = dash.getTracksFor('audio');
      const current = dash.getCurrentTrackFor('audio');
      return {tracks, selected:tracks.findIndex(t => t.index === current?.index),
        select:index => dash.setCurrentTrack(tracks[index])};
    }
    const tracks = Array.from(this.video.audioTracks || []);
    return {tracks, selected:tracks.findIndex(t => t.enabled),
      select:index => {
        tracks[index].enabled = true;
        tracks.forEach((t, i) => { if (i !== index) t.enabled = false; });
      }};
  }

  async update(action = 'get', value, attempt = 0) {
    this.cancel();
    const serial = this.serial;
    const state = this.current();
    if (!state.playing) { this.reset(); return; }
    this.track.disabled = this.channel.disabled = true;
    this.notice.textContent = action === 'get' ? '正在读取音轨…' : '正在切换…';
    try {
      let tracks, selected, channel, canSelect;
      if (state.native) {
        const audio = await state.native.bridge.audio(state.native.session, action, value);
        tracks = audio.tracks || [];
        selected = audio.track;
        channel = audio.channel;
        canSelect = tracks.length > 0 && channel > 0;
      } else {
        const list = this.browserTracks(state);
        if (action === 'track') list.select(value);
        if (action === 'channel') await this.output.select(value);
        tracks = list.tracks.map((t,id) => {
          const name = t.label || t.name || t.labels?.[0]?.text;
          const language = t.lang || t.language;
          return {id, name:[...new Set([name,language].filter(Boolean))].join(' · ')};
        });
        selected = list.selected;
        channel = this.output.channel;
        canSelect = Boolean(window.AudioContext || window.webkitAudioContext) && !state.systemHls;
      }
      if (serial !== this.serial) return;
      this.track.replaceChildren(...tracks.map((t,i) => new Option(t.name || '音轨 '+(i+1), String(t.id))));
      if (!tracks.length) this.track.add(new Option('默认音轨', ''));
      const chosen = action === 'track' ? value : selected;
      if (tracks.some(t => t.id === chosen)) this.track.value = String(chosen);
      this.track.disabled = tracks.length < 2;
      this.channel.value = String(action === 'channel' ? value : [3,4].includes(channel) ? channel : 1);
      this.channel.disabled = !canSelect;
      this.notice.textContent = canSelect ? '切换立即生效。双语混在一起时，可分别试听左、右声道。' :
        '当前播放方式或音频暂不支持单独选择左右声道。';
      if (action === 'get' && (!tracks.length || (state.native && !canSelect)) && attempt < 3) {
        this.retry = setTimeout(() => this.update('get', undefined, attempt + 1), 900);
      }
    } catch (error) {
      if (serial !== this.serial) return;
      if (action !== 'get') await this.update();
      if (this.dialog.open && state.epoch === this.current().epoch) {
        this.notice.textContent = error.message || '音频切换失败，请稍后重试。';
      }
    }
  }
}
