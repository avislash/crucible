/**
 * PROVISIONAL tool mapping (open question Q-8).
 *
 * This table is the mock's guess at how tools map to feed labels, commands
 * and routes. Replace it when the hub defines the mapping.
 */

import type { BadgeTone } from '../components/Badge';

const MAX_COMMAND_LENGTH = 300;

export interface ToolType {
  readonly label: string;
  readonly tone: BadgeTone;
}

export interface ToolClassification {
  readonly type: ToolType;
  readonly command: string;
  readonly route: string;
}

function isPlainObject(value: unknown): value is Record<string, unknown> {
  return typeof value === 'object' && value !== null && !Array.isArray(value);
}

export function inputString(input: unknown, key: string): string | undefined {
  if (!isPlainObject(input)) {
    return undefined;
  }
  const value = input[key];
  return typeof value === 'string' ? value : undefined;
}

function firstStringValue(input: unknown): string | undefined {
  if (!isPlainObject(input)) {
    return undefined;
  }
  for (const value of Object.values(input)) {
    if (typeof value === 'string') {
      return value;
    }
  }
  return undefined;
}

function singleLine(value: string): string {
  const lines = value.split(/\r?\n/);
  const first = (lines[0] ?? '').trim();
  return lines.length > 1 ? `${first} …` : first;
}

function capCommand(value: string): string {
  return value.length > MAX_COMMAND_LENGTH ? `${value.slice(0, MAX_COMMAND_LENGTH - 1)}…` : value;
}

function withArgument(prefix: string, argument: string | undefined): string {
  return argument === undefined ? prefix : `${prefix} ${singleLine(argument)}`;
}

function editCommand(
  tool: string,
  argument: string | undefined,
  machine: string,
): ToolClassification {
  return {
    type: { label: 'edit', tone: 'edit' },
    command: capCommand(withArgument(tool, argument)),
    route: machine,
  };
}

function readCommand(
  tool: string,
  argument: string | undefined,
  machine: string,
): ToolClassification {
  return {
    type: { label: 'read', tone: 'bash' },
    command: capCommand(withArgument(tool, argument)),
    route: machine,
  };
}

function webCommand(
  tool: string,
  argument: string | undefined,
  machine: string,
): ToolClassification {
  return {
    type: { label: 'web', tone: 'bash' },
    command: capCommand(withArgument(tool, argument)),
    route: machine,
  };
}

function classifyMcp(tool: string, input: unknown): ToolClassification | undefined {
  const rest = tool.slice('mcp__'.length);
  const separator = rest.indexOf('__');
  if (separator <= 0 || separator + 2 >= rest.length) {
    return undefined;
  }

  const server = rest.slice(0, separator);
  const name = rest.slice(separator + 2);
  const first = firstStringValue(input);
  const command = withArgument(`${server}.${name}`, first);
  return {
    type: { label: 'mcp', tone: 'mcp' },
    command: capCommand(command),
    route: `hub → ${server}`,
  };
}

export function classifyTool(
  tool: string | undefined,
  input: unknown,
  machine: string,
): ToolClassification {
  if (tool === undefined) {
    return {
      type: { label: 'tool', tone: 'bash' },
      command: 'tool call',
      route: machine,
    };
  }

  if (tool.startsWith('mcp__')) {
    const mcp = classifyMcp(tool, input);
    if (mcp !== undefined) {
      return mcp;
    }
  }

  switch (tool) {
    case 'Bash': {
      const command = inputString(input, 'command');
      return {
        type: { label: 'bash', tone: 'bash' },
        command: capCommand(command === undefined ? 'Bash' : singleLine(command)),
        route: machine,
      };
    }
    case 'Edit':
    case 'MultiEdit':
    case 'Write':
      return editCommand(tool, inputString(input, 'file_path'), machine);
    case 'NotebookEdit':
      return editCommand(
        tool,
        inputString(input, 'notebook_path') ?? inputString(input, 'file_path'),
        machine,
      );
    case 'Task':
    case 'Agent': {
      const description = inputString(input, 'description');
      const subagentType = inputString(input, 'subagent_type');
      let command = description === undefined ? 'Task:' : `Task: ${singleLine(description)}`;
      if (subagentType !== undefined) {
        command += ` (${singleLine(subagentType)})`;
      }
      return {
        type: { label: 'task', tone: 'task' },
        command: capCommand(command),
        route: machine,
      };
    }
    case 'Read':
      return readCommand(tool, inputString(input, 'file_path'), machine);
    case 'NotebookRead':
      return readCommand(
        tool,
        inputString(input, 'file_path') ?? inputString(input, 'notebook_path'),
        machine,
      );
    case 'Grep':
    case 'Glob':
      return readCommand(tool, inputString(input, 'pattern'), machine);
    case 'LS':
      return readCommand(tool, inputString(input, 'path'), machine);
    case 'WebFetch':
      return webCommand(tool, inputString(input, 'url'), machine);
    case 'WebSearch':
      return webCommand(tool, inputString(input, 'query'), machine);
    default: {
      const first = firstStringValue(input);
      return {
        type: { label: 'tool', tone: 'bash' },
        command: capCommand(withArgument(tool, first)),
        route: machine,
      };
    }
  }
}
