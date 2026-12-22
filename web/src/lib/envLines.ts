// A stack's .env as its lines. Editing one variable rewrites only that
// line, so comments, quotes and every other line stay exactly as written.

export interface EnvLine {
  text: string;
  // Unset for lines that set no variable. The value is what ${VAR} gets:
  // everything after the first =, quotes included (parseEnvContent in
  // internal/compose/loader.go).
  key?: string;
  value?: string;
  // A line that is no variable, comment or blank line, such as the rest of
  // a value quoted over several lines. A deploy skips it.
  stray?: boolean;
}

export function parseEnvLines(text: string): EnvLine[] {
  return text.split('\n').map((line) => {
    const body = line.trim();
    const eq = body.indexOf('=');
    if (!body || body.startsWith('#')) return { text: line };
    if (eq <= 0) return { text: line, stray: true };
    return { text: line, key: body.slice(0, eq).trim(), value: body.slice(eq + 1) };
  });
}

export function serializeEnvLines(lines: EnvLine[]): string {
  return lines.map((l) => l.text).join('\n');
}

export function setEnvLine(line: EnvLine, key: string, value: string): EnvLine {
  const indent = /^\s*/.exec(line.text)![0];
  const cr = line.text.endsWith('\r') ? '\r' : '';
  return { key, value, text: `${indent}${key}=${value}${cr}` };
}

// Adds a variable as the last line, before the file's final newline.
export function addEnvLine(lines: EnvLine[], key: string, value: string): { lines: EnvLine[]; index: number } {
  const added = setEnvLine({ text: '' }, key, value);
  const last = lines.at(-1);
  if (last && last.text !== '') return { lines: [...lines, added], index: lines.length };
  const before = lines.slice(0, -1);
  return { lines: [...before, added, { text: '' }], index: before.length };
}
