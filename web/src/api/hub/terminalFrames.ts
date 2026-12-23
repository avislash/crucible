/**
 * Binary frame layout shared by the browser terminal view and the hub relay:
 * one byte of type, four bytes of stream id (big-endian), then the payload.
 * Control payloads are JSON; data payloads are raw terminal bytes.
 */
export const TERMINAL_FRAME = {
  HELLO: 0x01,
  SESSIONS: 0x02,
  OPEN: 0x10,
  OPENED: 0x11,
  OPEN_FAILED: 0x12,
  DATA: 0x20,
  RESIZE: 0x21,
  VIEWS: 0x22,
  EXIT: 0x23,
  CLOSE: 0x24,
  PING: 0x30,
  PONG: 0x31,
  ERROR: 0x40,
} as const;

const HEADER_BYTES = 5;

export interface DataFrame {
  readonly kind: 'data';
  readonly streamId: number;
  readonly payload: Uint8Array;
}

export interface ResizeFrame {
  readonly kind: 'resize';
  readonly streamId: number;
  readonly cols: number;
  readonly rows: number;
}

export interface ViewsFrame {
  readonly kind: 'views';
  readonly streamId: number;
  readonly views: number;
}

export interface ExitFrame {
  readonly kind: 'exit';
  readonly streamId: number;
  readonly code: number | null;
}

export interface CloseFrame {
  readonly kind: 'close';
  readonly streamId: number;
}

export interface ErrorFrame {
  readonly kind: 'error';
  readonly streamId: number;
  readonly error: string;
}

export interface UnknownFrame {
  readonly kind: 'unknown';
  readonly streamId: number;
  readonly type: number;
  readonly payload: Uint8Array;
}

export type TerminalFrame =
  DataFrame | ResizeFrame | ViewsFrame | ExitFrame | CloseFrame | ErrorFrame | UnknownFrame;

const encoder = new TextEncoder();
const decoder = new TextDecoder();

function isRecord(value: unknown): value is Record<string, unknown> {
  return typeof value === 'object' && value !== null && !Array.isArray(value);
}

function readJson(payload: Uint8Array): Record<string, unknown> | null {
  let parsed: unknown;
  try {
    parsed = JSON.parse(decoder.decode(payload));
  } catch {
    return null;
  }
  return isRecord(parsed) ? parsed : null;
}

function readFiniteNumber(value: unknown): number | null {
  return typeof value === 'number' && Number.isFinite(value) ? value : null;
}

/** Encode any frame: `[type][stream id big-endian][payload]`. */
export function encodeFrame(type: number, streamId: number, payload: Uint8Array): ArrayBuffer {
  const frame = new Uint8Array(HEADER_BYTES + payload.length);
  const view = new DataView(frame.buffer);
  view.setUint8(0, type & 0xff);
  view.setUint32(1, streamId >>> 0, false);
  frame.set(payload, HEADER_BYTES);
  return frame.buffer;
}

/** Encode a JSON control payload. */
export function encodeJsonFrame(type: number, streamId: number, body: unknown): ArrayBuffer {
  return encodeFrame(type, streamId, encoder.encode(JSON.stringify(body)));
}

/** Encode terminal input or output bytes. */
export function encodeData(streamId: number, data: string | Uint8Array): ArrayBuffer {
  const payload = typeof data === 'string' ? encoder.encode(data) : data;
  return encodeFrame(TERMINAL_FRAME.DATA, streamId, payload);
}

export function encodeResize(streamId: number, cols: number, rows: number): ArrayBuffer {
  return encodeJsonFrame(TERMINAL_FRAME.RESIZE, streamId, { cols, rows });
}

export function encodeClose(streamId: number): ArrayBuffer {
  return encodeFrame(TERMINAL_FRAME.CLOSE, streamId, new Uint8Array(0));
}

/** Decode one binary WebSocket message, or null when it is malformed. */
export function decodeFrame(data: ArrayBuffer | Uint8Array): TerminalFrame | null {
  const bytes = data instanceof Uint8Array ? data : new Uint8Array(data);
  if (bytes.length < HEADER_BYTES) {
    return null;
  }

  const view = new DataView(bytes.buffer, bytes.byteOffset, bytes.byteLength);
  const type = view.getUint8(0);
  const streamId = view.getUint32(1, false);
  const payload = bytes.subarray(HEADER_BYTES);

  switch (type) {
    case TERMINAL_FRAME.DATA:
      return { kind: 'data', streamId, payload };
    case TERMINAL_FRAME.RESIZE: {
      const body = readJson(payload);
      const cols = body === null ? null : readFiniteNumber(body.cols);
      const rows = body === null ? null : readFiniteNumber(body.rows);
      if (cols === null || rows === null) {
        return null;
      }
      return { kind: 'resize', streamId, cols, rows };
    }
    case TERMINAL_FRAME.VIEWS: {
      const body = readJson(payload);
      const views = body === null ? null : readFiniteNumber(body.views);
      if (views === null) {
        return null;
      }
      return { kind: 'views', streamId, views };
    }
    case TERMINAL_FRAME.EXIT: {
      const body = readJson(payload);
      if (body === null) {
        return null;
      }
      const rawCode = body.code;
      if (rawCode === null) {
        return { kind: 'exit', streamId, code: null };
      }
      const code = readFiniteNumber(rawCode);
      return code === null ? null : { kind: 'exit', streamId, code };
    }
    case TERMINAL_FRAME.CLOSE:
      return { kind: 'close', streamId };
    case TERMINAL_FRAME.ERROR: {
      const body = readJson(payload);
      const error = body === null ? null : body.error;
      if (typeof error !== 'string') {
        return null;
      }
      return { kind: 'error', streamId, error };
    }
    default:
      return { kind: 'unknown', streamId, type, payload };
  }
}
