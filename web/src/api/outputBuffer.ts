/**
 * Terminal output kept while no listener is attached is capped at 64 KiB.
 * When the buffer grows past that, whole lines are dropped from the start so
 * the replay always begins at a line boundary.
 */
export const OUTPUT_BUFFER_LIMIT = 64 * 1024;

export function appendToOutputBuffer(buffer: string, chunk: string): string {
  const next = buffer + chunk;
  if (next.length <= OUTPUT_BUFFER_LIMIT) {
    return next;
  }
  const cut = next.length - OUTPUT_BUFFER_LIMIT;
  const newline = next.indexOf('\n', cut);
  return next.slice(newline === -1 ? cut : newline + 1);
}
