import { describe, expect, it } from 'vitest';
import { classifyTool } from './classify';

describe('classifyTool', () => {
  it('maps Bash to the command', () => {
    expect(classifyTool('Bash', { command: 'go test ./...' }, 'laptop')).toEqual({
      type: { label: 'bash', tone: 'bash' },
      command: 'go test ./...',
      route: 'laptop',
    });
  });

  it('maps the edit family', () => {
    for (const tool of ['Edit', 'MultiEdit', 'Write']) {
      expect(classifyTool(tool, { file_path: '/work/example-project/main.go' }, 'laptop')).toEqual({
        type: { label: 'edit', tone: 'edit' },
        command: `${tool} /work/example-project/main.go`,
        route: 'laptop',
      });
    }

    expect(
      classifyTool('NotebookEdit', { notebook_path: '/work/example-project/notes.ipynb' }, 'laptop')
        .command,
    ).toBe('NotebookEdit /work/example-project/notes.ipynb');
  });

  it('maps Task and Agent', () => {
    expect(
      classifyTool(
        'Task',
        { description: 'Find the failing test', subagent_type: 'Explore' },
        'laptop',
      ),
    ).toEqual({
      type: { label: 'task', tone: 'task' },
      command: 'Task: Find the failing test (Explore)',
      route: 'laptop',
    });

    expect(classifyTool('Agent', { description: 'Summarize' }, 'laptop').command).toBe(
      'Task: Summarize',
    );
  });

  it('maps MCP tools and parses server and name', () => {
    expect(classifyTool('mcp__a__b', { query: 'release notes' }, 'laptop')).toEqual({
      type: { label: 'mcp', tone: 'mcp' },
      command: 'a.b release notes',
      route: 'hub → a',
    });

    expect(classifyTool('mcp__search__query', null, 'laptop').command).toBe('search.query');
    expect(classifyTool('mcp__search__query', null, 'laptop').route).toBe('hub → search');
  });

  it('maps the read family', () => {
    expect(
      classifyTool('Read', { file_path: '/work/example-project/main.go' }, 'laptop').command,
    ).toBe('Read /work/example-project/main.go');
    expect(classifyTool('Grep', { pattern: 'TODO' }, 'laptop').command).toBe('Grep TODO');
    expect(classifyTool('Glob', { pattern: '**/*.ts' }, 'laptop').command).toBe('Glob **/*.ts');
    expect(classifyTool('LS', { path: '/work' }, 'laptop').command).toBe('LS /work');
    expect(
      classifyTool('NotebookRead', { file_path: '/work/example-project/notes.ipynb' }, 'laptop')
        .command,
    ).toBe('NotebookRead /work/example-project/notes.ipynb');
  });

  it('maps web tools', () => {
    expect(classifyTool('WebFetch', { url: 'notes-page' }, 'laptop').command).toBe(
      'WebFetch notes-page',
    );
    expect(classifyTool('WebSearch', { query: 'release notes' }, 'laptop').command).toBe(
      'WebSearch release notes',
    );
  });

  it('maps anything else and uses the first string input value', () => {
    expect(classifyTool('Fancy', { name: 'alpha', count: 2 }, 'laptop')).toEqual({
      type: { label: 'tool', tone: 'bash' },
      command: 'Fancy alpha',
      route: 'laptop',
    });
  });

  it('handles a missing tool', () => {
    expect(classifyTool(undefined, {}, 'laptop')).toEqual({
      type: { label: 'tool', tone: 'bash' },
      command: 'tool call',
      route: 'laptop',
    });
  });

  it('keeps only the first line of a multi-line command', () => {
    expect(classifyTool('Bash', { command: 'go test ./...\ngo vet ./...' }, 'laptop').command).toBe(
      'go test ./... …',
    );
  });

  it('caps commands at 300 characters', () => {
    const result = classifyTool('Bash', { command: 'a'.repeat(400) }, 'laptop');
    expect(result.command).toHaveLength(300);
    expect(result.command.endsWith('…')).toBe(true);
  });

  it('uses just the prefix for missing or non-string arguments', () => {
    expect(classifyTool('Bash', 'not-an-object', 'laptop').command).toBe('Bash');
    expect(classifyTool('Bash', { command: 42 }, 'laptop').command).toBe('Bash');
    expect(classifyTool('Read', null, 'laptop').command).toBe('Read');
    expect(classifyTool('Edit', { file_path: 42 }, 'laptop').command).toBe('Edit');
    expect(classifyTool('Task', {}, 'laptop').command).toBe('Task:');
    expect(classifyTool('Fancy', null, 'laptop').command).toBe('Fancy');
    expect(classifyTool('WebSearch', { query: 42 }, 'laptop').command).toBe('WebSearch');
  });

  it('falls back to the generic mapping for malformed MCP names', () => {
    expect(classifyTool('mcp__bad', {}, 'laptop').type).toEqual({ label: 'tool', tone: 'bash' });
    expect(classifyTool('mcp__bad', {}, 'laptop').command).toBe('mcp__bad');
  });
});
