import { memo, type ReactElement } from 'react';
import { Badge } from '../components/Badge';
import { Icon } from '../components/Icon';
import { deepEqual } from '../state/equality';
import type { FeedGapItem, FeedItem, FeedRowItem, ResultColor } from './derive';
import { formatClock } from './format';
import styles from './FeedRow.module.css';

function resultClass(color: ResultColor): string {
  switch (color) {
    case 'ok':
      return styles.resultOk ?? '';
    case 'text':
      return styles.resultText ?? '';
    case 'danger':
      return styles.resultDanger ?? '';
    case 'muted':
      return styles.resultMuted ?? '';
  }
}

function RowContent({ item }: { readonly item: FeedRowItem }): ReactElement {
  return (
    <>
      <span className={styles.line1}>
        <Badge tone={item.type.tone}>{item.type.label}</Badge>
        <span className={styles.agent}>{item.agent}</span>
        <time className={styles.time} dateTime={item.at}>
          {formatClock(item.at)}
        </time>
      </span>
      <span className={styles.command} title={item.command}>
        {item.command}
      </span>
      <span className={styles.line3}>
        <span className={styles.route}>{item.route}</span>
        <span className={resultClass(item.result.color)}>{item.result.text}</span>
      </span>
    </>
  );
}

function GapContent({ item }: { readonly item: FeedGapItem }): ReactElement {
  return (
    <>
      <span className={styles.gapLine}>
        <span className={styles.gapText}>{item.text}</span>
        {item.agent === undefined ? null : <span className={styles.agent}>{item.agent}</span>}
        <time className={styles.time} dateTime={item.at}>
          {formatClock(item.at)}
        </time>
      </span>
      {item.detail === '' ? null : <span className={styles.gapDetail}>{item.detail}</span>}
    </>
  );
}

export interface FeedRowProps {
  readonly item: FeedItem;
  /** Called when a held approval row is selected. */
  readonly onSelectApproval?: (key: string) => void;
  /** Called when a failed row is opened in the inspector. */
  readonly onInspect?: (key: string) => void;
  /** Called when the row's × dismiss button is pressed. */
  readonly onDismiss?: (failureId: string) => void;
  /** Called when the row's undo control is pressed. */
  readonly onUndo?: (failureId: string) => void;
  readonly selected?: boolean;
  /** Hidden rows shown in the "Show hidden" view are dimmed. */
  readonly dimmed?: boolean;
}

function failureSummary(item: FeedRowItem | FeedGapItem): string {
  return item.kind === 'row' ? item.command : item.text;
}

function isFailureItem(item: FeedItem): boolean {
  return item.kind === 'row' ? item.result.text.startsWith('failed') : item.warning === true;
}

function FeedRowComponent({
  item,
  onSelectApproval,
  onInspect,
  onDismiss,
  onUndo,
  selected = false,
  dimmed = false,
}: FeedRowProps): ReactElement {
  const failureId = item.failureId;
  const failure = isFailureItem(item);
  const canDismiss = failure && failureId !== undefined && onDismiss !== undefined;
  const canUndo = failure && failureId !== undefined && onUndo !== undefined;
  const summary = failureSummary(item);
  const actions =
    canDismiss || canUndo ? (
      <span className={styles.rowActions}>
        {canUndo ? (
          <button
            type="button"
            className={styles.undoButton}
            aria-label={`Undo hide: ${summary}`}
            onClick={() => {
              onUndo(failureId);
            }}
          >
            Undo
          </button>
        ) : null}
        {canDismiss ? (
          <button
            type="button"
            className={styles.dismissButton}
            aria-label={`Hide failure: ${summary}`}
            title={`Hide failure: ${summary}`}
            onClick={() => {
              onDismiss(failureId);
            }}
          >
            <Icon name="x" size={12} />
          </button>
        ) : null}
      </span>
    ) : null;

  if (item.kind === 'gap') {
    const gapClasses = [
      styles.gap,
      item.warning === true ? styles.gapWarning : undefined,
      selected ? styles.rowSelected : undefined,
      dimmed ? styles.rowDimmed : undefined,
    ]
      .filter((value): value is string => value !== undefined && value !== '')
      .join(' ');
    const content = <GapContent item={item} />;
    return (
      <li className={gapClasses} data-tone={item.warning === true ? 'warn' : undefined}>
        <div className={styles.rowLayout}>
          <div className={styles.rowMain}>
            {item.warning === true && onInspect !== undefined ? (
              <button
                type="button"
                className={styles.rowButton}
                aria-label={item.text}
                aria-pressed={selected}
                onClick={() => {
                  onInspect(item.key);
                }}
              >
                {content}
              </button>
            ) : (
              content
            )}
          </div>
          {actions}
        </div>
      </li>
    );
  }

  const approvalKey = item.approvalKey;
  const classes = [
    styles.row,
    selected ? styles.rowSelected : undefined,
    dimmed ? styles.rowDimmed : undefined,
  ]
    .filter((value): value is string => value !== undefined && value !== '')
    .join(' ');

  return (
    <li className={classes}>
      <div className={styles.rowLayout}>
        <div className={styles.rowMain}>
          {approvalKey !== null && onSelectApproval !== undefined ? (
            <button
              type="button"
              className={styles.rowButton}
              aria-label={`${item.command}, ${item.result.text}`}
              aria-pressed={selected}
              onClick={() => {
                onSelectApproval(approvalKey);
              }}
            >
              <RowContent item={item} />
            </button>
          ) : onInspect !== undefined && item.result.color === 'danger' ? (
            <button
              type="button"
              className={styles.rowButton}
              aria-label={`${item.command}, ${item.result.text}`}
              aria-pressed={selected}
              onClick={() => {
                onInspect(item.key);
              }}
            >
              <RowContent item={item} />
            </button>
          ) : (
            <RowContent item={item} />
          )}
        </div>
        {actions}
      </div>
    </li>
  );
}

export const FeedRow = memo(FeedRowComponent, (previous, next) => {
  return (
    previous.selected === next.selected &&
    previous.dimmed === next.dimmed &&
    deepEqual(previous.item, next.item) &&
    (previous.onSelectApproval === undefined) === (next.onSelectApproval === undefined) &&
    (previous.onInspect === undefined) === (next.onInspect === undefined) &&
    (previous.onDismiss === undefined) === (next.onDismiss === undefined) &&
    (previous.onUndo === undefined) === (next.onUndo === undefined)
  );
});
