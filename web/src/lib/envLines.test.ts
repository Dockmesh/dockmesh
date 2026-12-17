import { describe, expect, it } from 'vitest';
import { DISABLED_PREFIX, envLineText, parseEnvLines, serializeEnvLines, setDisabled } from './envLines';

const file = [
  '# database',
  'PW="s3cr3t pw"',
  "DOLLAR='a$b'",
  '',
  'export TZ=UTC # zone',
  `${DISABLED_PREFIX}OLD=1`,
  'CERT="line1',
  'line2"',
  'AFTER=x',
  ''
].join('\n');

describe('envLines', () => {
  it('reads every line and writes the file back unchanged', () => {
    const lines = parseEnvLines(file);
    expect(serializeEnvLines(lines)).toBe(file);
    const vars = lines.filter((l) => l.key !== undefined);
    expect(vars.map((l) => l.key)).toEqual(['PW', 'DOLLAR', 'TZ', 'OLD', 'CERT', 'AFTER']);
    expect(vars[0].value).toBe('"s3cr3t pw"');
    expect(vars[3].disabled).toBe(true);
    expect(vars[4].multiline).toBe(true);
  });

  it('editing one variable keeps quotes and the other lines', () => {
    const lines = parseEnvLines(file);
    const i = lines.findIndex((l) => l.key === 'DOLLAR');
    lines[i] = { ...lines[i], text: envLineText('DOLLAR', "'a$c'", false, lines[i].lead) };
    expect(serializeEnvLines(lines)).toBe(file.replace("'a$b'", "'a$c'"));
  });

  it('ends a quoted value where compose ends it', () => {
    const lines = parseEnvLines('NOTE="a\nb" # c\nDB_PASSWORD=hunter2\nQ="x\\"\ny"\n');
    expect(lines.filter((l) => l.key).map((l) => l.key)).toEqual(['NOTE', 'DB_PASSWORD', 'Q']);
    expect(lines.find((l) => l.key === 'Q')?.multiline).toBe(true);
  });

  it('disables and enables a variable without losing its value', () => {
    const lines = parseEnvLines(file);
    const i = lines.findIndex((l) => l.key === 'TZ');
    const off = setDisabled(lines[i], true);
    expect(off.text).toBe(`${DISABLED_PREFIX}export TZ=UTC # zone`);
    const back = parseEnvLines(off.text)[0];
    expect(back.disabled).toBe(true);
    expect(setDisabled(back, false).text).toBe('export TZ=UTC # zone');
    const multi = lines.find((l) => l.key === 'CERT')!;
    expect(setDisabled(multi, true)).toBe(multi);
  });
});
