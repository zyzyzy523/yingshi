'use strict';

// Preserve a small copy of the last displayed image while the decoder
// fetches a new position. The video and its controls stay attached.
class VideoSeekPreview {
  constructor(video, canvas, showBuffer) {
    this.video = video;
    this.canvas = canvas;
    this.showBuffer = showBuffer;
    this.context = canvas.getContext('2d');
    this.enabled = false;
    this.pending = false;
    this.saved = false;
    this.generation = 0;
    this.captureTimer = null;
    this.seekTimer = null;
    this.frame = null;
    video.addEventListener('loadeddata', () => this.capture());
    video.addEventListener('playing', () => this.scheduleCapture());
    video.addEventListener('pause', () => {
      this.stopCapture();
      this.capture();
    });
    video.addEventListener('seeking', () => this.beginSeek());
    for (const event of ['seeked', 'canplay']) {
      video.addEventListener(event, () => this.awaitFrame());
    }
  }

  start() {
    this.enabled = true;
  }

  reset() {
    this.enabled = this.saved = false;
    this.endPlayback();
    this.canvas.width = this.canvas.height = 1;
  }

  endPlayback() {
    this.pending = false;
    this.generation++;
    this.stopCapture();
    this.cancelFrameWait();
    this.canvas.hidden = true;
  }

  stopCapture() {
    clearTimeout(this.captureTimer);
    this.captureTimer = null;
  }

  scheduleCapture() {
    if (!this.enabled || this.pending || this.video.paused || this.video.ended || this.captureTimer !== null) return;
    this.captureTimer = setTimeout(() => {
      this.captureTimer = null;
      this.capture();
      this.scheduleCapture();
    }, 250);
  }

  capture() {
    const video = this.video;
    if (!this.enabled || this.pending || video.seeking || video.readyState < 2 ||
      !video.videoWidth || !video.videoHeight || !this.context || document.hidden) return;
    const scale = Math.min(1, 800 / Math.max(video.videoWidth, video.videoHeight));
    const width = Math.max(1, Math.round(video.videoWidth * scale));
    const height = Math.max(1, Math.round(video.videoHeight * scale));
    if (this.canvas.width !== width || this.canvas.height !== height) {
      this.canvas.width = width;
      this.canvas.height = height;
      this.saved = false;
    }
    try {
      this.context.drawImage(video, 0, 0, width, height);
      this.saved = true;
    } catch {
      // Some media surfaces cannot be drawn into a canvas.
    }
  }

  beginSeek() {
    if (!this.enabled || !this.video.seeking) return;
    this.generation++;
    this.stopCapture();
    this.cancelFrameWait();
    this.pending = true;
    this.canvas.hidden = !this.saved;
    this.seekTimer = setTimeout(() => {
      this.seekTimer = null;
      if (this.pending) this.showBuffer(true);
    }, 150);
  }

  cancelFrameWait() {
    clearTimeout(this.seekTimer);
    this.seekTimer = null;
    if (this.frame !== null) this.video.cancelVideoFrameCallback?.(this.frame);
    this.frame = null;
  }

  awaitFrame() {
    if (!this.pending || this.video.seeking || this.video.readyState < 2) return;
    this.cancelFrameWait();
    const generation = this.generation;
    const finish = () => {
      if (!this.pending || generation !== this.generation || this.video.seeking || this.video.readyState < 2) return;
      this.cancelFrameWait();
      this.pending = false;
      this.canvas.hidden = true;
      this.showBuffer(false);
      this.capture();
      this.scheduleCapture();
    };
    if (this.video.requestVideoFrameCallback && this.video.videoWidth) {
      this.frame = this.video.requestVideoFrameCallback((_, frame) => {
        if (Math.abs(frame.mediaTime - this.video.currentTime) < 1) finish();
      });
      // In paused playback the sought image can already have been submitted
      // before seeked fires, so another frame callback may never arrive.
      this.seekTimer = setTimeout(finish, this.video.paused ? 120 : 450);
    } else {
      this.seekTimer = setTimeout(finish, 60);
    }
  }
}
