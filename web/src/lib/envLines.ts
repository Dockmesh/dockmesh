// A stack's .env as its lines. Editing one variable rewrites only that
// line, so comments, quotes and every other line stay exactly as written.

// A disabled variable stays in the file as a comment with this prefix:
// docker compose and Dockmesh's legacy reading both skip it.
export const DISABLED_PREFIX = '#dockmesh:disabled ';

export interface EnvLine {
  text: string;
  key?: string;
  // The value as written after '=', quotes included.
  value?: string;
  disabled?: boolean;
  // A quoted value that spans lines; shown, not edited in place.
  multiline?: boolean;
  lead?: string;
}

const varLine = /^(\s*(?:export\s+)?)([A-Za-z_][A-Za-z0-9_.-]*)\s*=(.*)$/;

function openQuote(value: string): string | null {
  const v = value.trimStart();
  const q = v[0];
  if (q !== '"' && q !== "'") return null;
  const rest = v.slice(1);
  for (let i = 0; i < rest.length; i++) {
    if (q === '"' && rest[i] === '\\') {
      i++;
      continue;
    }
    if (rest[i] === q) return null;
  }
  return q;
}

export function parseEnvLines(text: string): EnvLine[] {
  const raw = text.split('\n');
  if (raw.length && raw[raw.length - 1] === '') raw.pop();
  const out: EnvLine[] = [];
  for (let i = 0; i < raw.length; i++) {
    const line = raw[i];
    const disabled = line.startsWith(DISABLED_PREFIX);
    const body = disabled ? line.slice(DISABLED_PREFIX.length) : line;
    const m = disabled || !/^\s*#/.test(line) ? varLine.exec(body) : null;
    if (!m) {
      out.push({ text: line });
      continue;
    }
    const entry: EnvLine = { text: line, lead: m[1], key: m[2], value: m[3], disabled };
    const q = disabled ? null : openQuote(m[3]);
    if (q) {
      const parts = [line];
      while (i + 1 < raw.length) {
        i++;
        parts.push(raw[i]);
        if (raw[i].trimEnd().endsWith(q)) break;
      }
      entry.text = parts.join('\n');
      entry.value = entry.text.slice(entry.text.indexOf('=') + 1);
      entry.multiline = true;
    }
    out.push(entry);
  }
  return out;
}

export function envLineText(key: string, value: string, disabled = false, lead = ''): string {
  return (disabled ? DISABLED_PREFIX : '') + lead + key + '=' + value;
}

export function serializeEnvLines(lines: EnvLine[]): string {
  return lines.length ? lines.map((l) => l.text).join('\n') + '\n' : '';
}

// setDisabled turns a variable's line into the disabled comment or back.
export function setDisabled(line: EnvLine, disabled: boolean): EnvLine {
  if (line.key === undefined || line.multiline) return line;
  return { ...line, disabled, text: envLineText(line.key, line.value ?? '', disabled, line.lead) };
}
