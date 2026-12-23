/**
 * Every time window used by the live map, the header chips and the session
 * aggregates lives here so fading behaviour is defined in one place.
 */

export const MINUTE_MS = 60_000;

/** A node is "live" and draws a pulse for this long after an event. */
export const LIVE_WINDOW_MS = 3_000;
/** A node gets the busy halo for this long after an event. */
export const BUSY_WINDOW_MS = 10_000;
/** A failed spoke turns red for this long. */
export const FAILURE_HIGHLIGHT_MS = 10_000;
/** Kept as an alias for the old failure highlight window. */
export const FAILURE_WINDOW_MS = FAILURE_HIGHLIGHT_MS;
/** Spinner appears once a model request has been running for this long. */
export const SPINNER_DELAY_MS = 5_000;
/** A turn.end wave lives for this long. */
export const WAVE_DURATION_MS = 3_600;

/** Error badges show at full strength for this long after a failure. */
export const ERROR_BADGE_FULL_MS = 10 * MINUTE_MS;
/** Error badges finish fading out, and count no failures older than this. */
export const ERROR_BADGE_FADE_MS = 30 * MINUTE_MS;
/** Idle tool and MCP nodes and edges dim after this long without use. */
export const NODE_IDLE_DIM_MS = 5 * MINUTE_MS;
/** Idle tool and MCP nodes and edges are removed after this long without use. */
export const NODE_IDLE_REMOVE_MS = 30 * MINUTE_MS;
/** Ended sessions (and idle sessions once they start fading) fade over this long. */
export const SESSION_FADE_MS = 2 * MINUTE_MS;
export const SESSION_END_FADE_MS = SESSION_FADE_MS;
/** Sessions idle longer than this without session.end start to fade out. */
export const SESSION_IDLE_FADE_START_MS = 30 * MINUTE_MS;
/** Crashed or killed sessions are gone from the map after this idle time. */
export const SESSION_IDLE_REMOVE_MS = SESSION_IDLE_FADE_START_MS + SESSION_FADE_MS;

/** Header "Agents" counts sessions active within this window. */
export const AGENTS_ACTIVE_WINDOW_MS = 30 * MINUTE_MS;
/** Header "Live" counts token rates from calls in flight or finished recently. */
export const LIVE_TPS_WINDOW_MS = 10_000;

export const MAX_ROOT_AGENTS = 3;
export const MAX_CHILDREN = 4;
export const MAX_HUB_STATIONS = 8;

/** Opacity used when an idle node dims (before it is removed). */
export const IDLE_DIM_OPACITY = 0.35;
