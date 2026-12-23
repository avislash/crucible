import { render, screen } from '@testing-library/react';
import { describe, expect, it } from 'vitest';
import { Badge, type BadgeTone } from './Badge';
import badgeStyles from './Badge.module.css';
import { Chip } from './Chip';
import { ContextRing } from './ContextRing';
import { MeterBar } from './MeterBar';
import meterStyles from './MeterBar.module.css';
import { StatusDot } from './StatusDot';
import dotStyles from './StatusDot.module.css';

describe('ContextRing', () => {
  it('renders the percentage, color and accessible label', () => {
    const { container } = render(<ContextRing percent={70} size="core" label="laptop" />);

    expect(screen.getByRole('img', { name: 'laptop: 70% of context used' })).toBeInTheDocument();
    expect(screen.getByText('70%')).toBeInTheDocument();

    const circles = container.querySelectorAll('circle');
    const track = circles[0];
    const value = circles[1];
    expect(track?.getAttribute('stroke')).toBe('var(--track-ring)');
    expect(value?.getAttribute('stroke')).toBe('var(--warn)');

    const text = container.querySelector('text');
    expect(text?.getAttribute('fill')).toBe('var(--warn)');
  });

  it('uses danger at 90 percent and clamps out-of-range values', () => {
    const { container, rerender } = render(
      <ContextRing percent={90} size="card" label="spark-01" />,
    );
    expect(container.querySelectorAll('circle')[1]?.getAttribute('stroke')).toBe('var(--danger)');

    rerender(<ContextRing percent={-5} size="header" label="spark-01" />);
    expect(screen.getByText('0%')).toBeInTheDocument();
    expect(screen.getByRole('img', { name: 'spark-01: 0% of context used' })).toBeInTheDocument();

    rerender(<ContextRing percent={150} size="header" label="spark-01" />);
    expect(screen.getByText('100%')).toBeInTheDocument();
    expect(screen.getByRole('img', { name: 'spark-01: 100% of context used' })).toBeInTheDocument();
  });

  it('shows a dash and a muted ring when the context percentage is unknown', () => {
    const { container } = render(<ContextRing percent={null} size="card" label="spark-01" />);

    expect(screen.getByText('—%')).toBeInTheDocument();
    expect(screen.getByRole('img', { name: 'spark-01: —% of context used' })).toBeInTheDocument();
    expect(container.querySelectorAll('circle')[1]?.getAttribute('stroke')).toBe(
      'var(--text-muted)',
    );
  });
});

describe('Chip', () => {
  it('reflects pressed state through aria-pressed', () => {
    const { rerender } = render(
      <Chip variant="filter" pressed>
        Inspector
      </Chip>,
    );
    expect(screen.getByRole('button', { name: 'Inspector' })).toHaveAttribute(
      'aria-pressed',
      'true',
    );

    rerender(
      <Chip variant="filter" pressed={false}>
        Inspector
      </Chip>,
    );
    expect(screen.getByRole('button', { name: 'Inspector' })).toHaveAttribute(
      'aria-pressed',
      'false',
    );
  });

  it('omits aria-pressed when pressed is not given', () => {
    render(<Chip variant="dashed">+ New</Chip>);
    expect(screen.getByRole('button', { name: '+ New' })).not.toHaveAttribute('aria-pressed');
  });

  it('supports the disabled state', () => {
    render(
      <Chip variant="dashed" disabled>
        + New
      </Chip>,
    );
    expect(screen.getByRole('button', { name: '+ New' })).toBeDisabled();
  });
});

describe('MeterBar', () => {
  it('sets the fill width from the clamped percentage', () => {
    const { container, rerender } = render(
      <MeterBar label="cpu" value="37%" percent={50} color="var(--ok)" />,
    );
    const fillClass = meterStyles.fill ?? '';
    expect(fillClass).not.toBe('');
    const fill = container.querySelector(`.${fillClass}`);
    expect(fill).not.toBeNull();
    if (fill instanceof HTMLElement) {
      expect(fill.style.width).toBe('50%');
    }

    rerender(<MeterBar label="cpu" value="0%" percent={0} color="var(--ok)" />);
    const clampedFill = container.querySelector(`.${fillClass}`);
    expect(clampedFill).not.toBeNull();
    if (clampedFill instanceof HTMLElement) {
      expect(clampedFill.style.width).toBe('2%');
    }
  });
});

describe('StatusDot', () => {
  it('adds the blink class only when live', () => {
    const liveClass = dotStyles.live ?? '';
    expect(liveClass).not.toBe('');

    const { container, rerender } = render(<StatusDot color="var(--ok)" live />);
    const live = container.querySelector('span');
    expect(live?.getAttribute('aria-hidden')).toBe('true');
    expect(live?.className).toContain(liveClass);

    rerender(<StatusDot color="var(--ok)" />);
    expect(container.querySelector('span')?.className).not.toContain(liveClass);
  });
});

describe('Badge', () => {
  it('applies every tone class', () => {
    const tones: readonly BadgeTone[] = ['llm', 'bash', 'mcp', 'edit', 'task', 'ok', 'danger'];

    for (const tone of tones) {
      const toneClass = badgeStyles[tone] ?? '';
      expect(toneClass).not.toBe('');
      const { container, unmount } = render(<Badge tone={tone}>{tone}</Badge>);
      const badge = container.querySelector('span');
      expect(badge?.className).toContain(toneClass);
      expect(badge?.textContent).toBe(tone);
      unmount();
    }
  });
});
