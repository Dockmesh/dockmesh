import { describe, expect, it } from 'vitest';
import { MAX_LABEL_PORTS, labelPorts } from './_site';

describe('labelPorts', () => {
  it.each([
    [undefined, []],
    ['8080', [8080]],
    ['8080, 9000', [8080, 9000]],
    ['', []],
    ['8080,', []],
    ['8080,ssh', []],
    ['0', []],
    ['65536', []],
    ['8000-8010', []],
    ['1e3', []],
    ['+8080', []],
    [Array(MAX_LABEL_PORTS + 1).fill('1').join(','), []]
  ])('%s', (v, want) => {
    expect(labelPorts(v)).toEqual(want);
  });
});
