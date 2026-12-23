const ENCODING = '0123456789ABCDEFGHJKMNPQRSTVWXYZ';
const TIME_LENGTH = 10;
const RANDOM_LENGTH = 16;
const RANDOM_BITS = 80n;
const MAX_RANDOM = (1n << RANDOM_BITS) - 1n;

function encodeTime(timestamp: number): string {
  let value = Math.max(0, Math.floor(timestamp));
  let out = '';
  for (let index = 0; index < TIME_LENGTH; index += 1) {
    out = `${ENCODING[value % 32] ?? '0'}${out}`;
    value = Math.floor(value / 32);
  }
  return out;
}

function encodeRandom(randomValue: bigint): string {
  let value = randomValue;
  let out = '';
  for (let index = 0; index < RANDOM_LENGTH; index += 1) {
    out = `${ENCODING[Number(value % 32n)] ?? '0'}${out}`;
    value /= 32n;
  }
  return out;
}

function drawRandom(random: () => number): bigint {
  let value = 0n;
  for (let index = 0; index < 10; index += 1) {
    const byte = Math.min(255, Math.max(0, Math.floor(random() * 256)));
    value = (value << 8n) | BigInt(byte);
  }
  return value;
}

export function createUlidFactory(random: () => number, now: () => number): () => string {
  let lastTimestamp = -1;
  let lastRandom = 0n;
  return () => {
    const timestamp = Math.max(0, Math.floor(now()));
    if (timestamp === lastTimestamp) {
      lastRandom = lastRandom >= MAX_RANDOM ? 0n : lastRandom + 1n;
    } else {
      lastTimestamp = timestamp;
      lastRandom = drawRandom(random);
    }
    return `${encodeTime(timestamp)}${encodeRandom(lastRandom)}`;
  };
}

export function decodeUlidTime(ulid: string): number {
  const timePart = ulid.slice(0, TIME_LENGTH);
  let value = 0;
  for (const character of timePart) {
    const index = ENCODING.indexOf(character.toUpperCase());
    if (index < 0) {
      return Number.NaN;
    }
    value = value * 32 + index;
  }
  return value;
}

const defaultFactory = createUlidFactory(Math.random, Date.now);

export function newEventId(): string {
  return `evt_${defaultFactory()}`;
}
