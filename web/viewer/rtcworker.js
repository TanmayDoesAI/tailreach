// tailreach — direct video (see "direct video" in app.js). Runs as an RTCRtpScriptTransform:
// each video frame, as soon as WebRTC has all of it, goes to the page for WebCodecs to
// decode and draw, without waiting in the browser's jitter buffer. The frame also carries
// on to the browser's own decoder, whose loss recovery (keyframe requests) we keep, unless
// the page says direct video recovers losses itself ({native: false}): then only keyframes
// go on, so the hidden <video> has a recent picture should it be needed again.
'use strict';

let native = true;
self.onmessage = (e) => { if (typeof e.data?.native === 'boolean') native = e.data.native; };

self.onrtctransform = (e) => {
  const { readable, writable } = e.transformer;
  readable.pipeThrough(new TransformStream({
    transform(frame, out) {
      const data = frame.data.slice(0);
      const key = frame.type === 'key';
      self.postMessage({ data, key, ts: frame.timestamp }, [data]);
      if (native || key) out.enqueue(frame);
    },
  })).pipeTo(writable).catch(() => {});
};

self.postMessage({ ready: true });   // the page waits for this: Chrome drops a transform event that comes sooner
