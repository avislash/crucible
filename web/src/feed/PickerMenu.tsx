import {
  useEffect,
  useId,
  useMemo,
  useRef,
  useState,
  type KeyboardEvent,
  type ReactElement,
} from 'react';
import { Icon } from '../components/Icon';
import { StatusDot } from '../components/StatusDot';
import styles from './PickerMenu.module.css';

export interface PickerOption {
  readonly key: string;
  readonly label: string;
  readonly selected?: boolean;
  readonly onSelect: () => void;
  readonly group?: string;
  readonly failureCount?: number;
  readonly activity?: string;
  readonly statusColor?: string;
}

export interface PickerMenuProps {
  readonly triggerLabel: string;
  readonly ariaLabel: string;
  readonly listLabel: string;
  readonly options: readonly PickerOption[];
  readonly olderOptions?: readonly PickerOption[];
  readonly olderLabel?: string;
  readonly emptyLabel?: string | undefined;
}

const FILTER_THRESHOLD = 8;

export function PickerMenu({
  triggerLabel,
  ariaLabel,
  listLabel,
  options,
  olderOptions = [],
  olderLabel = 'Older',
  emptyLabel = 'No matches',
}: PickerMenuProps): ReactElement {
  const [open, setOpen] = useState(false);
  const [query, setQuery] = useState('');
  const [activeIndex, setActiveIndex] = useState(-1);
  const [olderOpen, setOlderOpen] = useState(false);
  const triggerRef = useRef<HTMLButtonElement | null>(null);
  const containerRef = useRef<HTMLDivElement | null>(null);
  const searchRef = useRef<HTMLInputElement | null>(null);
  const listId = useId();

  const total = options.length + olderOptions.length;
  const showFilter = total > FILTER_THRESHOLD;
  const trimmedQuery = query.trim();

  const visibleActive = useMemo(
    () =>
      options.filter(
        (option) =>
          trimmedQuery === '' || option.label.toLowerCase().includes(trimmedQuery.toLowerCase()),
      ),
    [options, trimmedQuery],
  );
  const visibleOlder = useMemo(
    () =>
      olderOptions.filter(
        (option) =>
          trimmedQuery === '' || option.label.toLowerCase().includes(trimmedQuery.toLowerCase()),
      ),
    [olderOptions, trimmedQuery],
  );
  const flat = useMemo(
    () => [...visibleActive, ...(olderOpen ? visibleOlder : [])],
    [visibleActive, visibleOlder, olderOpen],
  );

  useEffect(() => {
    if (!open) {
      return;
    }
    if (showFilter) {
      searchRef.current?.focus();
    } else {
      containerRef.current?.focus();
    }
  }, [open, showFilter]);

  const close = (): void => {
    setOpen(false);
    setQuery('');
    setActiveIndex(-1);
    setOlderOpen(false);
    triggerRef.current?.focus();
  };

  const select = (option: PickerOption): void => {
    option.onSelect();
    close();
  };

  const move = (delta: number): void => {
    if (flat.length === 0) {
      return;
    }
    setActiveIndex((current) => {
      if (current < 0) {
        return delta > 0 ? 0 : flat.length - 1;
      }
      return (current + delta + flat.length) % flat.length;
    });
  };

  const onKeyDown = (event: KeyboardEvent<HTMLDivElement>): void => {
    if (event.key === 'ArrowDown') {
      event.preventDefault();
      move(1);
    } else if (event.key === 'ArrowUp') {
      event.preventDefault();
      move(-1);
    } else if (event.key === 'Enter') {
      event.preventDefault();
      const target = flat[activeIndex] ?? flat[0];
      if (target !== undefined) {
        select(target);
      }
    } else if (event.key === 'Escape') {
      event.preventDefault();
      event.stopPropagation();
      close();
    }
  };

  const openMenu = (): void => {
    setOpen(true);
    setQuery('');
    setOlderOpen(false);
    setActiveIndex(-1);
  };

  const renderOption = (option: PickerOption, index: number): ReactElement => (
    <div
      key={option.key}
      role="option"
      aria-selected={option.selected === true}
      className={index === activeIndex ? `${styles.option} ${styles.optionActive}` : styles.option}
      onMouseEnter={() => {
        setActiveIndex(index);
      }}
      onClick={() => {
        select(option);
      }}
    >
      <span className={styles.optionLabel}>
        {option.statusColor === undefined ? null : (
          <StatusDot color={option.statusColor} size={6} />
        )}
        <span>{option.label}</span>
      </span>{' '}
      <span className={styles.optionMeta}>
        {option.activity === undefined ? null : (
          <span className={styles.optionActivity}>{option.activity}</span>
        )}
        {option.failureCount === undefined || option.failureCount <= 0 ? null : (
          <span className={styles.failureCount}>{option.failureCount}</span>
        )}
        {option.selected === true ? <span aria-hidden="true"> ✓</span> : null}
      </span>
    </div>
  );

  const renderOptions = (entries: readonly PickerOption[], offset: number): ReactElement[] => {
    const rendered: ReactElement[] = [];
    let previousGroup: string | undefined;
    entries.forEach((option, index) => {
      if (option.group !== undefined && option.group !== previousGroup) {
        rendered.push(
          <div
            key={`group:${offset}:${option.group}`}
            role="presentation"
            className={styles.groupLabel}
          >
            {option.group}
          </div>,
        );
      }
      previousGroup = option.group;
      rendered.push(renderOption(option, offset + index));
    });
    return rendered;
  };

  return (
    <div className={styles.wrap}>
      <button
        ref={triggerRef}
        type="button"
        className={styles.trigger}
        aria-label={ariaLabel}
        aria-haspopup="listbox"
        aria-expanded={open}
        aria-controls={open ? listId : undefined}
        onClick={() => {
          if (open) {
            close();
          } else {
            openMenu();
          }
        }}
        onKeyDown={(event) => {
          if (event.key === 'ArrowDown' || event.key === 'Enter' || event.key === ' ') {
            event.preventDefault();
            if (open) {
              setActiveIndex(0);
            } else {
              openMenu();
            }
          }
        }}
      >
        <span className={styles.triggerLabel}>{triggerLabel}</span>
        <Icon name="chevron-down" size={11} className={styles.caret} />
      </button>
      {open ? (
        <div ref={containerRef} className={styles.popover} tabIndex={-1} onKeyDown={onKeyDown}>
          {showFilter ? (
            <input
              ref={searchRef}
              type="search"
              className={styles.filter}
              aria-label={`Filter ${listLabel}`}
              placeholder="Filter…"
              value={query}
              onChange={(event) => {
                setQuery(event.target.value);
                setActiveIndex(-1);
              }}
            />
          ) : null}
          <div id={listId} role="listbox" aria-label={listLabel} className={styles.list}>
            {renderOptions(visibleActive, 0)}
            {visibleOlder.length > 0 ? (
              <>
                <button
                  type="button"
                  className={styles.groupToggle}
                  aria-expanded={olderOpen}
                  onClick={() => {
                    setOlderOpen((current) => !current);
                  }}
                >
                  <Icon
                    name="chevron-down"
                    size={11}
                    className={
                      olderOpen
                        ? `${styles.groupChevron} ${styles.groupChevronOpen}`
                        : styles.groupChevron
                    }
                  />
                  <span>
                    {olderLabel} ({visibleOlder.length})
                  </span>
                </button>
                {olderOpen ? renderOptions(visibleOlder, visibleActive.length) : null}
              </>
            ) : null}
            {flat.length === 0 ? (
              <div className={styles.empty}>{trimmedQuery === '' ? emptyLabel : 'No matches'}</div>
            ) : null}
          </div>
        </div>
      ) : null}
    </div>
  );
}
