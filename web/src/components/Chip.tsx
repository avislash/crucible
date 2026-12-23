import type { ButtonHTMLAttributes, ReactElement } from 'react';
import styles from './Chip.module.css';

export interface ChipProps extends ButtonHTMLAttributes<HTMLButtonElement> {
  readonly variant: 'tab' | 'filter' | 'dashed';
  readonly pressed?: boolean;
}

export function Chip({ variant, pressed, className, children, ...rest }: ChipProps): ReactElement {
  const classes = [
    styles.chip,
    styles[variant],
    pressed === true ? styles.pressed : undefined,
    className,
  ]
    .filter((value): value is string => value !== undefined && value !== '')
    .join(' ');

  return (
    <button
      {...rest}
      type="button"
      className={classes}
      {...(pressed === undefined ? {} : { 'aria-pressed': pressed })}
    >
      {children}
    </button>
  );
}
