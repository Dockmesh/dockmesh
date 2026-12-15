import type { ComposeKeyWarning } from '$lib/api';

const maxKeys = 8;

// summarizeKeyWarnings lists the keys by service for a toast, as
// "web: ulimits, init; db: shm_size", cut after a few keys.
export function summarizeKeyWarnings(warnings: ComposeKeyWarning[]): string {
  const groups = new Map<string, string[]>();
  for (const w of warnings.slice(0, maxKeys)) {
    const service = w.service ?? '';
    groups.set(service, [...(groups.get(service) ?? []), w.key]);
  }
  const text = [...groups].map(([service, keys]) => (service ? `${service}: ` : '') + keys.join(', ')).join('; ');
  return warnings.length > maxKeys ? `${text}, …` : text;
}
