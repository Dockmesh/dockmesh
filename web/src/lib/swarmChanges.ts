import type { SwarmChange } from '$lib/api';

// One line per change: "image nginx:1 → nginx:2", "env +DEBUG −OLD ~TOKEN".
// Values only come for fields the server sends them for.
export function changeText(c: SwarmChange): string {
  const keys = [
    ...(c.added ?? []).map((k) => `+${k}`),
    ...(c.removed ?? []).map((k) => `−${k}`),
    ...(c.changed ?? []).map((k) => `~${k}`)
  ];
  if (keys.length > 0) return `${c.field} ${keys.join(' ')}`;
  if (c.from !== undefined || c.to !== undefined) return `${c.field} ${c.from || '—'} → ${c.to || '—'}`;
  return c.field;
}

export function changesText(changes: SwarmChange[]): string {
  return changes.map(changeText).join('; ');
}
