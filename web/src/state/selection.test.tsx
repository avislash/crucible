import { fireEvent, render, screen } from '@testing-library/react';
import type { ReactElement } from 'react';
import { describe, expect, it } from 'vitest';
import { nodeKey, type NodeRef } from './nodes';
import { SelectionProvider } from './SelectionProvider';
import { useSelection } from './selection';

const AGENT_A: NodeRef = { kind: 'agent', session: 'cs_aaaaaaaaaaaaaaaa' };
const AGENT_B: NodeRef = { kind: 'agent', session: 'cs_bbbbbbbbbbbbbbbb' };

function Probe(): ReactElement {
  const { selected, select, toggle, clear } = useSelection();
  return (
    <div>
      <span data-testid="selected">{selected === null ? 'none' : nodeKey(selected)}</span>
      <button
        type="button"
        onClick={() => {
          select(AGENT_A);
        }}
      >
        select a
      </button>
      <button
        type="button"
        onClick={() => {
          toggle(AGENT_A);
        }}
      >
        toggle a
      </button>
      <button
        type="button"
        onClick={() => {
          toggle(AGENT_B);
        }}
      >
        toggle b
      </button>
      <button
        type="button"
        onClick={() => {
          clear();
        }}
      >
        clear
      </button>
    </div>
  );
}

function selectedText(): string {
  return screen.getByTestId('selected').textContent;
}

describe('SelectionProvider', () => {
  it('selects a node', () => {
    render(
      <SelectionProvider>
        <Probe />
      </SelectionProvider>,
    );

    expect(selectedText()).toBe('none');
    fireEvent.click(screen.getByRole('button', { name: 'select a' }));
    expect(selectedText()).toBe('agent:cs_aaaaaaaaaaaaaaaa');
  });

  it('toggling the selected node clears the selection', () => {
    render(
      <SelectionProvider>
        <Probe />
      </SelectionProvider>,
    );

    fireEvent.click(screen.getByRole('button', { name: 'select a' }));
    fireEvent.click(screen.getByRole('button', { name: 'toggle a' }));
    expect(selectedText()).toBe('none');
  });

  it('toggling another node selects it', () => {
    render(
      <SelectionProvider>
        <Probe />
      </SelectionProvider>,
    );

    fireEvent.click(screen.getByRole('button', { name: 'select a' }));
    fireEvent.click(screen.getByRole('button', { name: 'toggle b' }));
    expect(selectedText()).toBe('agent:cs_bbbbbbbbbbbbbbbb');
  });

  it('clears the selection', () => {
    render(
      <SelectionProvider>
        <Probe />
      </SelectionProvider>,
    );

    fireEvent.click(screen.getByRole('button', { name: 'select a' }));
    fireEvent.click(screen.getByRole('button', { name: 'clear' }));
    expect(selectedText()).toBe('none');
  });

  it('throws outside a provider', () => {
    expect(() => render(<Probe />)).toThrow(/SelectionProvider/);
  });
});
