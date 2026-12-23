import { useId, useMemo, useState, type ReactElement } from 'react';
import { Chip } from '../components/Chip';
import { href } from '../layout/route';
import { useEvents } from '../state/hub';
import { useSelection } from '../state/selection';
import { useNow } from '../state/useNow';
import {
  deriveSessionRows,
  filterSessionRows,
  groupSessionRows,
  SESSION_FILTERS,
  type SessionFilter,
  type SessionRow,
  type SessionStateTone,
} from './derive';
import styles from './SessionsPage.module.css';

function stateClass(tone: SessionStateTone): string {
  switch (tone) {
    case 'ok':
      return styles.stateOk ?? '';
    case 'warn':
      return styles.stateWarn ?? '';
    case 'muted':
      return styles.stateMuted ?? '';
  }
}

function badgeClass(row: SessionRow): string {
  switch (row.badgeTone) {
    case 'claude':
      return styles.badgeClaude ?? '';
    case 'hermes':
      return styles.badgeHermes ?? '';
    case 'other':
      return styles.badgeOther ?? '';
  }
}

function SessionRowView({
  row,
  selected,
  onSelect,
}: {
  readonly row: SessionRow;
  readonly selected: boolean;
  readonly onSelect: () => void;
}): ReactElement {
  return (
    <button
      type="button"
      className={selected ? `${styles.row} ${styles.rowSelected}` : styles.row}
      aria-pressed={selected}
      onClick={onSelect}
    >
      <span className={`${styles.badge} ${badgeClass(row)}`}>{row.badge}</span>
      <span className={styles.rowBody}>
        <span className={styles.rowLabel}>{row.label}</span>
        <span className={styles.rowTitle}>{row.title}</span>
        <span className={styles.rowWhere}>{row.where}</span>
      </span>
      <span className={styles.rowMeta}>
        <span className={stateClass(row.stateTone)}>{row.state}</span>
        <span className={styles.rowStats}>{row.stats}</span>
      </span>
    </button>
  );
}

function ResumeBox({ machine }: { readonly machine: string }): ReactElement {
  return (
    <div className={styles.resumeBox}>
      <div className={styles.runsOn}>
        <span>Runs on</span>
        <span className={styles.machineChip}>
          <span className={styles.machineDot} aria-hidden="true" />
          {machine}
        </span>
        <span className={styles.pairedNote}>(the name it paired with)</span>
      </div>
      <button
        type="button"
        className={styles.resumeButton}
        disabled
        aria-disabled="true"
        title="Resume arrives in a later version"
      >
        Resume
      </button>
      <p className={styles.resumeNote}>Resume arrives in a later version.</p>
    </div>
  );
}

function SessionDetail({ row }: { readonly row: SessionRow }): ReactElement {
  const { select } = useSelection();

  return (
    <aside aria-label="Selected session" className={styles.detail}>
      <div className={styles.detailHead}>
        <div className={styles.detailWhere}>
          <span className={styles.detailLabel}>{row.label}</span>
          <span className={`${styles.badge} ${badgeClass(row)} ${styles.detailBadge}`}>
            {row.harnessName}
          </span>
          <span>{row.where}</span>
        </div>
        <div className={styles.detailTitle}>{row.title}</div>
      </div>

      <div className={styles.facts}>
        <span className={styles.factLabel}>Started</span>
        <span>{row.startedText}</span>
        <span className={styles.factLabel}>Last active</span>
        <span>{row.lastActiveText}</span>
        <span className={styles.factLabel}>Turns · tools</span>
        <span>{row.turnsText}</span>
        <span className={styles.factLabel}>Tokens</span>
        <span className={styles.mono}>{row.tokensText}</span>
      </div>

      <div className={styles.promptBox}>
        <span className={styles.promptLabel}>First prompt</span>
        <span className={styles.promptText}>{row.firstPromptText}</span>
        <span className={styles.promptLabel}>Last answer</span>
        <span className={styles.answerText}>{row.lastAnswer ?? '—'}</span>
      </div>

      {row.active ? (
        <a
          className={styles.primaryAction}
          href={href({ name: 'home' })}
          onClick={() => {
            select({ kind: 'agent', session: row.id });
          }}
        >
          Open live session
        </a>
      ) : null}

      {row.canResume ? <ResumeBox machine={row.machine} /> : null}

      {row.offline ? (
        <p role="note" className={styles.offlineNote}>
          {row.machine} is offline. The transcript is readable here; resuming needs the machine
          online.
        </p>
      ) : null}

      <a className={styles.transcriptLink} href={href({ name: 'session', id: row.id })}>
        View transcript
      </a>
    </aside>
  );
}

export function SessionsPage(): ReactElement {
  const events = useEvents();
  const now = useNow(1000);
  const [query, setQuery] = useState('');
  const [filter, setFilter] = useState<SessionFilter>('all');
  const [selectedId, setSelectedId] = useState<string | null>(null);
  const searchId = useId();

  const rows = useMemo(() => deriveSessionRows(events, now), [events, now]);
  const visible = useMemo(() => filterSessionRows(rows, filter, query), [rows, filter, query]);
  const groups = useMemo(() => groupSessionRows(visible, now), [visible, now]);

  const selected = visible.find((row) => row.id === selectedId) ?? visible[0] ?? null;

  return (
    <div className={styles.page}>
      <div className={styles.toolbar}>
        <h1 className={styles.title}>Sessions</h1>
        <label htmlFor={searchId} className={styles.visuallyHidden}>
          Search sessions
        </label>
        <input
          id={searchId}
          type="search"
          className={styles.search}
          placeholder="Search prompts, folders, tools…"
          value={query}
          onChange={(event) => {
            setQuery(event.target.value);
          }}
        />
        <div role="group" aria-label="Filter sessions" className={styles.filters}>
          {SESSION_FILTERS.map((option) => (
            <Chip
              key={option.id}
              variant="filter"
              className={styles.filterChip}
              pressed={filter === option.id}
              onClick={() => {
                setFilter(option.id);
              }}
            >
              {option.label}
            </Chip>
          ))}
        </div>
      </div>

      <div className={styles.layout}>
        <section aria-label="Session list" className={styles.list}>
          {groups.length === 0 ? (
            <p className={styles.empty}>
              {rows.length === 0 ? 'No sessions yet.' : 'No sessions match your search.'}
            </p>
          ) : (
            groups.map((group) => (
              <div key={group.key} className={styles.group}>
                <h2 className={styles.groupLabel}>{group.label}</h2>
                {group.rows.map((row) => (
                  <SessionRowView
                    key={row.id}
                    row={row}
                    selected={selected?.id === row.id}
                    onSelect={() => {
                      setSelectedId(row.id);
                    }}
                  />
                ))}
              </div>
            ))
          )}
        </section>

        {selected === null ? (
          <aside aria-label="Selected session" className={styles.detail}>
            <p className={styles.empty}>Select a session to see its details.</p>
          </aside>
        ) : (
          <SessionDetail row={selected} />
        )}
      </div>
    </div>
  );
}
