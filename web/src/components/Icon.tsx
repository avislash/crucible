import type { ReactElement } from 'react';

export type IconName = 'chevron-left' | 'chevron-down' | 'x';

export interface IconProps {
  readonly name: IconName;
  readonly size?: number;
  readonly className?: string | undefined;
}

export function Icon({ name, size = 14, className }: IconProps): ReactElement {
  const common = {
    width: size,
    height: size,
    viewBox: '0 0 24 24',
    fill: 'none',
    stroke: 'currentColor',
    strokeWidth: 2,
    strokeLinecap: 'round',
    strokeLinejoin: 'round',
    'aria-hidden': 'true',
    focusable: 'false',
    ...(className === undefined ? {} : { className }),
  } as const;

  switch (name) {
    case 'chevron-left':
      return (
        <svg {...common}>
          <path d="M15 5 9 12l6 7" />
        </svg>
      );
    case 'chevron-down':
      return (
        <svg {...common}>
          <path d="m6 9 6 6 6-6" />
        </svg>
      );
    case 'x':
      return (
        <svg {...common}>
          <path d="M18 6 6 18M6 6l12 12" />
        </svg>
      );
  }
}
