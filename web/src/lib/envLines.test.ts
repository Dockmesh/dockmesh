import { describe, expect, it } from 'vitest';
import { addEnvLine, parseEnvLines, serializeEnvLines, setEnvLine } from './envLines';

const file = [
  '# database',
  'PW="s3cr3t pw"',
  "DOLLAR='a$b'",
  '',
  '  TZ=UTC # zone',
  'export LANG=C',
  'CERT="line1',
  'line2"',
  'NOTE="a',
  'AFTER=x"',
  'URL=http://h/?a=b',
  'EMPTY=',
  'no variable',
  '=x',
  'WIN="y"\r',
  ''
].join('\n');

// Mirrors parseEnvContent in internal/compose/loader.go.
const deployed = (text: string) =>
  text
    .split('\n')
    .map((l) => l.trim())
    .filter((l) => l && !l.startsWith('#') && l.includes('='));

const edit = (text: string, key: string, value: string) => {
  const lines = parseEnvLines(text);
  const i = lines.findIndex((l) => l.key === key);
  lines[i] = setEnvLine(lines[i], key, value);
  return serializeEnvLines(lines);
};

describe('envLines', () => {
  it.each([file, file.trimEnd(), '', '\n', '# only a comment', 'A=1\n\n\n', 'A=1\r\nB="2"\r\n'])(
    'writes a file back unchanged: %j',
    (text) => expect(serializeEnvLines(parseEnvLines(text))).toBe(text)
  );

  it('shows each variable with the value a deploy uses', () => {
    const vars = parseEnvLines(file).filter((l) => l.key !== undefined);
    expect(vars.map((l) => `${l.key}=${l.value}`)).toEqual(deployed(file).filter((l) => !l.startsWith('=')));
    expect(vars.find((l) => l.key === 'PW')?.value).toBe('"s3cr3t pw"');
  });

  it('names the lines a deploy skips', () => {
    const stray = parseEnvLines(file).filter((l) => l.stray);
    expect(stray.map((l) => l.text)).toEqual(['line2"', 'no variable', '=x']);
  });

  it('editing one variable changes no other line', () => {
    expect(edit(file, 'DOLLAR', "'a$c'")).toBe(file.replace("'a$b'", "'a$c'"));
    expect(edit(file, 'TZ', 'CET')).toBe(file.replace('  TZ=UTC # zone', '  TZ=CET'));
    expect(edit(file, 'WIN', 'z')).toBe(file.replace('WIN="y"\r', 'WIN=z\r'));
    expect(edit(file, 'AFTER', 'y')).toBe(file.replace('AFTER=x"', 'AFTER=y'));
  });

  it.each([
    ['', 'NEW=1\n', 0],
    ['A="1"\n', 'A="1"\nNEW=1\n', 1],
    ['A="1"', 'A="1"\nNEW=1', 1],
    ['# c\n\n', '# c\n\nNEW=1\n', 2]
  ])('adds a variable at the end of %j', (text, want, index) => {
    const added = addEnvLine(parseEnvLines(text), 'NEW', '1');
    expect(serializeEnvLines(added.lines)).toBe(want);
    expect(added.index).toBe(index);
  });
});
