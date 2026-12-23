export const tokens = {
  color: {
    bgApp: '#0B0E13',
    bgMap: '#0A0D12',
    bgMapGlow: '#111722',
    bgPanel: '#0E1218',
    bgRaised: '#12161D',
    bgTerminal: '#07090C',
    bgRowHover: '#141922',
    bgChipHover: '#1E252F',
    bgCardPressed: '#161C25',
    bgChipAlt: '#161B23',
    bgSelected: '#222A35',
    bgSegmentOn: '#2A323D',
    bgBubbleUser: '#1D2A3B',
    bgDisabled: '#1B212B',
    bgNode: '#121720',
    bgCoreTop: '#1C232E',
    bgBand: '#10151C',
    bgLoginGlow: '#121926',
    bgPairing: '#17140C',
    border: '#222A35',
    borderStrong: '#54647A',
    borderSubtle: '#1B212B',
    borderRow: '#161B23',
    borderDashed: '#566479',
    borderSelected: '#657485',
    borderCore: '#2E3744',
    borderBand: '#2C3542',
    trackRing: '#1F2630',
    mapCoreShadow: 'rgb(0 0 0 / 60%)',
    text: '#E6E9EE',
    textSecondary: '#C9D1DC',
    textMuted: '#9AA4B2',
    textFaint: '#728294',
    link: '#8FC1FF',
    linkHover: '#C2DDFF',
    ok: '#4ADE80',
    okBg: '#14302D',
    warn: '#F2B84B',
    warnBg: '#2B2312',
    warnBorder: '#5C4A1E',
    warnFg: '#FDE7B0',
    danger: '#F87171',
    dangerText: '#FCA5A5',
    dangerBg: '#2A1517',
    dangerBorder: '#5B2328',
    dangerFg: '#FECACA',
    dangerFgStrong: '#FEE2E2',
    kindCloud: '#8FC1FF',
    kindSpark: '#F2A65A',
    kindMcp: '#4FD1C5',
    kindTool: '#8B95A3',
    badgeLlmBg: '#1D2A3B',
    badgeLlmFg: '#8FC1FF',
    badgeBashBg: '#22272F',
    badgeBashFg: '#C9D1DC',
    badgeMcpBg: '#14302D',
    badgeMcpFg: '#4FD1C5',
    badgeEditBg: '#33261A',
    badgeEditFg: '#F2A65A',
    badgeTaskBg: '#22272F',
    badgeTaskFg: '#E6E9EE',
    buttonPrimaryBg: '#E6E9EE',
    buttonPrimaryFg: '#0B0E13',
  },
  font: {
    sans: 'Inter, system-ui, sans-serif',
    mono: "'JetBrains Mono', monospace",
  },
  fontSize: {
    fs10: '10px',
    fs11: '11px',
    fs12: '12px',
    fs13: '13px',
    fs14: '14px',
    fs15: '15px',
    fs16: '16px',
    fs17: '17px',
    fs18: '18px',
    fs20: '20px',
    fs22: '22px',
  },
  radius: {
    meter: '3px',
    badge: '4px',
    chip: '6px',
    card: '8px',
    panel: '10px',
    phoneCard: '12px',
    band: '13px',
    sheet: '14px',
    pill: '999px',
  },
  space: {
    space1: '1px',
    space2: '2px',
    space3: '3px',
    space4: '4px',
    space5: '5px',
    space6: '6px',
    space8: '8px',
    space10: '10px',
    space12: '12px',
    space14: '14px',
    space16: '16px',
    space20: '20px',
    space28: '28px',
  },
  motion: {
    blinkDuration: '1.6s',
  },
} as const;

function kebab(name: string): string {
  return name
    .replace(/([a-z0-9])([A-Z])/g, '$1-$2')
    .replace(/([a-zA-Z])([0-9])/g, '$1-$2')
    .toLowerCase();
}

function flattenTokens(): Readonly<Record<string, string>> {
  const variables: Record<string, string> = {};
  for (const [name, value] of Object.entries(tokens.color)) {
    variables[`--${kebab(name)}`] = value;
  }
  for (const [name, value] of Object.entries(tokens.font)) {
    variables[`--font-${kebab(name)}`] = value;
  }
  for (const [name, value] of Object.entries(tokens.fontSize)) {
    variables[`--${kebab(name)}`] = value;
  }
  for (const [name, value] of Object.entries(tokens.radius)) {
    variables[`--radius-${kebab(name)}`] = value;
  }
  for (const [name, value] of Object.entries(tokens.space)) {
    variables[`--${kebab(name)}`] = value;
  }
  for (const [name, value] of Object.entries(tokens.motion)) {
    variables[`--${kebab(name)}`] = value;
  }
  return variables;
}

export const cssTokens: Readonly<Record<string, string>> = flattenTokens();

export function contextColor(percent: number): string {
  const clamped = Math.min(100, Math.max(0, percent));
  if (clamped >= 90) return 'var(--danger)';
  if (clamped >= 70) return 'var(--warn)';
  return 'var(--text)';
}

export function meterWidth(percent: number): number {
  return Math.min(100, Math.max(2, percent));
}
