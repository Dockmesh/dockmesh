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
  // Leading whitespace and "export ", kept on rewrite.
  lead?: string;
}

const varLine = /^(\s*(?:export\s+)?)([A-Za-z_][A-Za-z0-9_.-]*)\s*=(.*)$/;

// closes reports whether s holds the closing quote q, skipping escapes
// inside double quotes as docker compose does.
function closes(s: string, q: string): boolean {
  for (let i = 0; i < s.length; i++) {
    if (q === '"' && s[i] === '\\') {
      i++;
      continue;
    }
    if (s[i] === q) return true;
  }
  return false;
}

function openQuote(value: string): string | null {
  const v = value.trimStart();
  const q = v[0];
  if (q !== '"' && q !== "'") return null;
  return closes(v.slice(1), q) ? null : q;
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
        if (closes(raw[i], q)) break;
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

export function setDisabled(line: EnvLine, disabled: boolean): EnvLine {
  if (line.key === undefined || line.multiline) return line;
  return { ...line, disabled, text: envLineText(line.key, line.value ?? '', disabled, line.lead) };
}
