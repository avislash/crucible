/** The longest folder name shown in a session label before truncation. */
export const MAX_SESSION_FOLDER_LENGTH = 16;

export function harnessDisplayName(harness: string): string {
  if (harness === 'claude-code') {
    return 'Claude Code';
  }
  if (harness === 'hermes') {
    return 'Hermes';
  }
  if (harness === '') {
    return 'Agent';
  }
  return `${harness.charAt(0).toUpperCase()}${harness.slice(1)}`;
}

function folderBasename(cwd: string): string | null {
  const trimmed = cwd.trim().replace(/[\\/]+$/, '');
  if (trimmed === '') {
    return null;
  }
  const parts = trimmed.split(/[\\/]+/);
  const base = parts[parts.length - 1] ?? '';
  return base === '' ? null : base;
}

function truncateFolder(folder: string): string {
  if (folder.length <= MAX_SESSION_FOLDER_LENGTH) {
    return folder;
  }
  return `${folder.slice(0, MAX_SESSION_FOLDER_LENGTH - 1)}…`;
}

function shortSessionId(id: string): string {
  const stripped = id.startsWith('cc_') || id.startsWith('cs_') ? id.slice(3) : id;
  return stripped.slice(0, 4);
}

/**
 * A session's display label: the basename of its cwd plus a short session id,
 * for example "crucible · 3f2a". Without a usable cwd the harness name takes
 * the folder's place.
 */
export function sessionLabel(id: string, cwd: string | undefined, harness: string): string {
  const shortId = shortSessionId(id);
  const folder = cwd === undefined ? null : folderBasename(cwd);
  const name = folder === null ? harnessDisplayName(harness) : truncateFolder(folder);
  return shortId === '' ? name : `${name} · ${shortId}`;
}
