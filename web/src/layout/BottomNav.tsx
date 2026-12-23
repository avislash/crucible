import type { ReactElement } from 'react';
import { useRoute, type Route } from './route';
import styles from './BottomNav.module.css';

type NavName = 'home' | 'approvals' | 'sessions' | 'machines';

interface NavItem {
  readonly name: NavName;
  readonly label: string;
  readonly href: string;
}

const ITEMS: readonly NavItem[] = [
  { name: 'home', label: 'Home', href: '#/' },
  { name: 'approvals', label: 'Approvals', href: '#/approvals' },
  { name: 'sessions', label: 'Sessions', href: '#/sessions' },
  { name: 'machines', label: 'Machines', href: '#/machines' },
];

function isCurrent(route: Route, name: NavName): boolean {
  if (name === 'sessions') {
    return route.name === 'sessions' || route.name === 'session';
  }
  return route.name === name;
}

function NavIcon({ name }: { readonly name: NavName }): ReactElement {
  const common = {
    width: 20,
    height: 20,
    viewBox: '0 0 24 24',
    fill: 'none',
    stroke: 'currentColor',
    strokeWidth: 1.8,
    strokeLinecap: 'round',
    strokeLinejoin: 'round',
    'aria-hidden': 'true',
  } as const;

  switch (name) {
    case 'home':
      return (
        <svg {...common}>
          <path d="M3 11l9-7 9 7" />
          <path d="M5 10v10h14V10" />
        </svg>
      );
    case 'approvals':
      return (
        <svg {...common}>
          <path d="M12 3l8 4v5c0 5-3.5 8-8 9-4.5-1-8-4-8-9V7z" />
          <path d="M9 12l2 2 4-4" />
        </svg>
      );
    case 'sessions':
      return (
        <svg {...common}>
          <path d="M4 5h16v11H8l-4 4z" />
        </svg>
      );
    case 'machines':
      return (
        <svg {...common}>
          <rect x="4" y="4" width="16" height="6" rx="1.5" />
          <rect x="4" y="14" width="16" height="6" rx="1.5" />
        </svg>
      );
  }
}

export interface BottomNavProps {
  readonly count: number;
}

export function BottomNav({ count }: BottomNavProps): ReactElement {
  const route = useRoute();

  return (
    <nav aria-label="Main" className={styles.nav}>
      {ITEMS.map((item) => {
        const current = isCurrent(route, item.name);
        const classes = [styles.item, current ? styles.current : undefined]
          .filter((value): value is string => value !== undefined && value !== '')
          .join(' ');
        return (
          <a
            key={item.name}
            href={item.href}
            className={classes}
            aria-current={current ? 'page' : undefined}
          >
            <span className={styles.icon}>
              <NavIcon name={item.name} />
            </span>
            <span>{item.label}</span>
            {item.name === 'approvals' && count > 0 ? (
              <span className={styles.badge} aria-label={`${count} waiting`}>
                {count}
              </span>
            ) : null}
          </a>
        );
      })}
    </nav>
  );
}
