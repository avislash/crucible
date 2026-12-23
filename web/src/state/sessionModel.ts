import { dataNumber, dataString } from '../api/data';
import type { CrucibleEvent } from '../api/event';
import { isTurnModelCall, modelFields } from '../api/mock/provisional';

/**
 * Per-session model selection state. A session's displayed model label and
 * context come from `turn` calls whose `model` equals the session's main
 * model:
 *
 * - the newest hook event carrying `data.model` (usually `session.start`);
 * - if there is no hook model yet, the model of the largest-context `turn`
 *   call seen;
 * - otherwise the most recent `turn` call's model.
 *
 * Turn calls on other models (for example subagent calls under the parent
 * session) are still recorded here, and still count in tokens, tok/s and
 * stations elsewhere, but they cannot replace the displayed values.
 */
export interface ContextReading {
  readonly tokens: number;
  readonly window: number;
  readonly at: number;
}

export interface ModelContextReading extends ContextReading {
  /**
   * Provenance for display reads. `turn` is true only when the reading came
   * from a `turn` model call; side calls (`title`, `quota`, `other`) never
   * produce display readings.
   */
  readonly turn: boolean;
}

export interface ModelRecord {
  /** Latest turn response context for this model. */
  latest: ModelContextReading | null;
  /** Largest turn response context seen for this model. */
  largest: ModelContextReading | null;
}

export interface SessionModelState {
  hookModel: string | null;
  hookModelAt: number;
  lastTurnModel: string | null;
  lastTurnAt: number;
  readonly models: Map<string, ModelRecord>;
  contextEvent: ContextReading | null;
}

export interface ModelDisplay {
  readonly model: string | null;
  readonly modelLabelAt: number;
  readonly context: ContextReading | null;
}

export function emptySessionModelState(): SessionModelState {
  return {
    hookModel: null,
    hookModelAt: 0,
    lastTurnModel: null,
    lastTurnAt: 0,
    models: new Map<string, ModelRecord>(),
    contextEvent: null,
  };
}

export function cloneSessionModelState(state: SessionModelState): SessionModelState {
  const models = new Map<string, ModelRecord>();
  for (const [model, record] of state.models) {
    models.set(model, {
      latest: record.latest === null ? null : { ...record.latest },
      largest: record.largest === null ? null : { ...record.largest },
    });
  }
  return {
    hookModel: state.hookModel,
    hookModelAt: state.hookModelAt,
    lastTurnModel: state.lastTurnModel,
    lastTurnAt: state.lastTurnAt,
    models,
    contextEvent: state.contextEvent === null ? null : { ...state.contextEvent },
  };
}

export function recordHookModel(
  state: SessionModelState,
  event: CrucibleEvent,
  ts: number,
): boolean {
  if (event.kind === 'model.request' || event.kind === 'model.response') {
    return false;
  }
  const model = dataString(event, 'model');
  if (model === undefined || model === '') {
    return false;
  }
  if (state.hookModel !== null && ts < state.hookModelAt) {
    return false;
  }
  if (state.hookModel === model && state.hookModelAt === ts) {
    return false;
  }
  state.hookModel = model;
  state.hookModelAt = ts;
  return true;
}

/**
 * Throws when a model call that is not a `turn` call is ever offered as a
 * display source. Display reads must call this before using a model call's
 * model or context, so a regression on any path fails loudly instead of
 * showing a background helper call's model or context.
 */
export function assertTurnModelCallForDisplay(event: CrucibleEvent): void {
  if (event.kind !== 'model.request' && event.kind !== 'model.response') {
    return;
  }
  if (isTurnModelCall(event)) {
    return;
  }
  const modelClass = dataString(event, 'class') ?? 'unknown';
  throw new Error(`non-turn model call (class ${modelClass}) cannot be used for display`);
}

/**
 * Throws when a stored model state contains any reading that did not come
 * from a `turn` model call. Every display read of the model state goes
 * through this helper.
 */
export function assertDisplayableModelState(state: SessionModelState): void {
  for (const [model, record] of state.models) {
    for (const reading of [record.latest, record.largest]) {
      if (reading !== null && !reading.turn) {
        throw new Error(`non-turn context reading for ${model} cannot be used for display`);
      }
    }
  }
}

export function recordTurnCall(
  state: SessionModelState,
  event: CrucibleEvent,
  ts: number,
): boolean {
  if (event.kind !== 'model.request' && event.kind !== 'model.response') {
    return false;
  }
  const turn = isTurnModelCall(event);
  if (!turn) {
    return false;
  }
  assertTurnModelCallForDisplay(event);
  const model = modelFields(event).model;
  if (model === undefined || model === '') {
    return false;
  }

  let changed = false;
  if (state.lastTurnModel === null || ts >= state.lastTurnAt) {
    if (state.lastTurnModel !== model || state.lastTurnAt !== ts) {
      state.lastTurnModel = model;
      state.lastTurnAt = ts;
      changed = true;
    }
  }

  if (event.kind === 'model.response') {
    const tokens = dataNumber(event, 'context_tokens');
    const window = dataNumber(event, 'context_window');
    if (tokens === undefined || window === undefined || window <= 0) {
      return changed;
    }
    const reading: ModelContextReading = { tokens, window, at: ts, turn };
    let record = state.models.get(model);
    if (record === undefined) {
      record = { latest: null, largest: null };
      state.models.set(model, record);
    }
    if (record.latest === null || ts >= record.latest.at) {
      record.latest = reading;
      changed = true;
    }
    if (
      record.largest === null ||
      tokens > record.largest.tokens ||
      (tokens === record.largest.tokens && ts >= record.largest.at)
    ) {
      record.largest = reading;
      changed = true;
    }
  }

  return changed;
}

export function recordContextEvent(
  state: SessionModelState,
  event: CrucibleEvent,
  ts: number,
): boolean {
  if (event.kind !== 'context') {
    return false;
  }
  const tokens = dataNumber(event, 'tokens_used');
  const window = dataNumber(event, 'window');
  if (tokens === undefined || window === undefined || window <= 0) {
    return false;
  }
  if (state.contextEvent !== null && ts < state.contextEvent.at) {
    return false;
  }
  state.contextEvent = { tokens, window, at: ts };
  return true;
}

export function accumulateSessionModel(
  state: SessionModelState,
  event: CrucibleEvent,
  ts: number,
  options: { readonly gateway: boolean },
): boolean {
  let changed = false;
  if (!options.gateway && recordHookModel(state, event, ts)) {
    changed = true;
  }
  if (recordTurnCall(state, event, ts)) {
    changed = true;
  }
  if (recordContextEvent(state, event, ts)) {
    changed = true;
  }
  return changed;
}

export function mergeSessionModelState(
  target: SessionModelState,
  source: SessionModelState,
): boolean {
  let changed = false;

  if (
    source.hookModel !== null &&
    (target.hookModel === null || source.hookModelAt > target.hookModelAt)
  ) {
    target.hookModel = source.hookModel;
    target.hookModelAt = source.hookModelAt;
    changed = true;
  }

  if (
    source.lastTurnModel !== null &&
    (target.lastTurnModel === null || source.lastTurnAt > target.lastTurnAt)
  ) {
    target.lastTurnModel = source.lastTurnModel;
    target.lastTurnAt = source.lastTurnAt;
    changed = true;
  }

  for (const [model, sourceRecord] of source.models) {
    let targetRecord = target.models.get(model);
    if (targetRecord === undefined) {
      targetRecord = { latest: null, largest: null };
      target.models.set(model, targetRecord);
    }
    const latest = sourceRecord.latest;
    if (latest !== null && (targetRecord.latest === null || latest.at > targetRecord.latest.at)) {
      targetRecord.latest = { ...latest };
      changed = true;
    }
    const largest = sourceRecord.largest;
    if (
      largest !== null &&
      (targetRecord.largest === null ||
        largest.tokens > targetRecord.largest.tokens ||
        (largest.tokens === targetRecord.largest.tokens && largest.at > targetRecord.largest.at))
    ) {
      targetRecord.largest = { ...largest };
      changed = true;
    }
  }

  if (
    source.contextEvent !== null &&
    (target.contextEvent === null || source.contextEvent.at > target.contextEvent.at)
  ) {
    target.contextEvent = { ...source.contextEvent };
    changed = true;
  }

  return changed;
}

export function largestContextModel(state: SessionModelState): string | null {
  assertDisplayableModelState(state);
  let bestModel: string | null = null;
  let best: ModelContextReading | null = null;
  for (const [model, record] of state.models) {
    const reading = record.largest;
    if (reading === null) {
      continue;
    }
    if (
      best === null ||
      reading.tokens > best.tokens ||
      (reading.tokens === best.tokens && reading.at > best.at) ||
      (reading.tokens === best.tokens &&
        reading.at === best.at &&
        bestModel !== null &&
        model.localeCompare(bestModel) < 0)
    ) {
      best = reading;
      bestModel = model;
    }
  }
  return bestModel;
}

export function effectiveModel(state: SessionModelState): string | null {
  assertDisplayableModelState(state);
  if (state.hookModel !== null) {
    return state.hookModel;
  }
  return largestContextModel(state) ?? state.lastTurnModel;
}

export function modelDisplay(state: SessionModelState): ModelDisplay {
  assertDisplayableModelState(state);
  const model = effectiveModel(state);
  const record = model === null ? undefined : state.models.get(model);
  const fromModel = record?.latest ?? null;
  const fromEvent = state.contextEvent;
  let context: ContextReading | null = fromModel;
  if (fromEvent !== null && (context === null || fromEvent.at > context.at)) {
    context = fromEvent;
  }

  let modelLabelAt = 0;
  if (model !== null) {
    if (state.hookModel === model) {
      modelLabelAt = Math.max(modelLabelAt, state.hookModelAt);
    }
    if (record?.latest !== null && record?.latest !== undefined) {
      modelLabelAt = Math.max(modelLabelAt, record.latest.at);
    }
    if (state.lastTurnModel === model) {
      modelLabelAt = Math.max(modelLabelAt, state.lastTurnAt);
    }
  }

  return { model, modelLabelAt, context };
}
