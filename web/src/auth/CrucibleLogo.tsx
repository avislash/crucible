import type { ReactElement } from 'react';

export interface CrucibleLogoProps {
  readonly size: number;
}

export function CrucibleLogo({ size }: CrucibleLogoProps): ReactElement {
  return (
    <svg
      width={size}
      height={size}
      viewBox="0 0 24 24"
      fill="none"
      stroke="var(--text)"
      strokeWidth={1.6}
      strokeLinecap="round"
      strokeLinejoin="round"
      aria-hidden="true"
    >
      <path d="M4 15h11l3-3H7z" />
      <path d="M9 15v3h4v-3" />
      <path d="M6 21h10" />
      <path d="M14 4l2 4" />
      <path d="M18 3l-1 4" />
    </svg>
  );
}
