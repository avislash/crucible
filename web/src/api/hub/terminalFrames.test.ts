import { describe, expect, it } from 'vitest';
import {
  decodeFrame,
  encodeClose,
  encodeData,
  encodeFrame,
  encodeJsonFrame,
  encodeResize,
  TERMINAL_FRAME,
} from './terminalFrames';

const decoder = new TextDecoder();

function bytes(frame: ArrayBuffer): Uint8Array {
  return new Uint8Array(frame);
}

describe('terminal frames', () => {
  it('lays out type, big-endian stream id and payload', () => {
    const frame = encodeFrame(TERMINAL_FRAME.DATA, 0x01020304, new Uint8Array([0x61, 0x62]));
    const raw = bytes(frame);

    expect([...raw]).toEqual([0x20, 0x01, 0x02, 0x03, 0x04, 0x61, 0x62]);
  });

  it('encodes data as UTF-8', () => {
    const frame = encodeData(0, 'héllo');
    const decoded = decodeFrame(frame);

    expect(decoded?.kind).toBe('data');
    if (decoded?.kind !== 'data') {
      return;
    }
    expect(decoder.decode(decoded.payload)).toBe('héllo');
  });

  it('encodes resize as JSON with the stream id', () => {
    const frame = encodeResize(0, 120, 40);
    const decoded = decodeFrame(frame);

    expect(decoded).toEqual({ kind: 'resize', streamId: 0, cols: 120, rows: 40 });
  });

  it('encodes close with an empty payload', () => {
    const frame = encodeClose(7);

    expect(bytes(frame)).toHaveLength(5);
    expect(decodeFrame(frame)).toEqual({ kind: 'close', streamId: 7 });
  });

  it('decodes views, exit and error control frames', () => {
    expect(decodeFrame(encodeJsonFrame(TERMINAL_FRAME.VIEWS, 0, { views: 3 }))).toEqual({
      kind: 'views',
      streamId: 0,
      views: 3,
    });
    expect(decodeFrame(encodeJsonFrame(TERMINAL_FRAME.EXIT, 0, { code: 0 }))).toEqual({
      kind: 'exit',
      streamId: 0,
      code: 0,
    });
    expect(decodeFrame(encodeJsonFrame(TERMINAL_FRAME.EXIT, 0, { code: null }))).toEqual({
      kind: 'exit',
      streamId: 0,
      code: null,
    });
    expect(
      decodeFrame(encodeJsonFrame(TERMINAL_FRAME.ERROR, 0, { error: 'machine_offline' })),
    ).toEqual({ kind: 'error', streamId: 0, error: 'machine_offline' });
  });

  it('accepts Uint8Array views as well as ArrayBuffers', () => {
    const frame = encodeData(0, 'x');
    const view = new Uint8Array(frame, 0, frame.byteLength);

    expect(decodeFrame(view)?.kind).toBe('data');
  });

  it('rejects a frame shorter than the header', () => {
    expect(decodeFrame(new Uint8Array([0x20, 0x00, 0x00]))).toBeNull();
  });

  it('rejects malformed control payloads', () => {
    const notJson = encodeFrame(TERMINAL_FRAME.RESIZE, 0, new TextEncoder().encode('{'));
    expect(decodeFrame(notJson)).toBeNull();

    const missingRows = encodeJsonFrame(TERMINAL_FRAME.RESIZE, 0, { cols: 80 });
    expect(decodeFrame(missingRows)).toBeNull();

    const badViews = encodeJsonFrame(TERMINAL_FRAME.VIEWS, 0, { views: 'many' });
    expect(decodeFrame(badViews)).toBeNull();

    const badExit = encodeJsonFrame(TERMINAL_FRAME.EXIT, 0, { code: 'zero' });
    expect(decodeFrame(badExit)).toBeNull();

    const badError = encodeJsonFrame(TERMINAL_FRAME.ERROR, 0, {});
    expect(decodeFrame(badError)).toBeNull();
  });

  it('returns unknown frames untouched', () => {
    const frame = encodeFrame(0x7f, 3, new Uint8Array([1, 2]));
    const decoded = decodeFrame(frame);

    expect(decoded).toEqual({
      kind: 'unknown',
      streamId: 3,
      type: 0x7f,
      payload: new Uint8Array([1, 2]),
    });
  });
});
