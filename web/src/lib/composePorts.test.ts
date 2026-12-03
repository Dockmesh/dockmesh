import { describe, expect, it } from 'vitest';
import { parseEndpoints } from './composePorts';

const show = (yaml: string) => parseEndpoints(yaml).map((e) => `${e.service} ${e.port} ${e.mode}`);
const svc = (ports: string) => `services:\n  web:\n    image: nginx\n${ports}`;

describe('parseEndpoints', () => {
  const cases: [string, string, string[]][] = [
    ['short form', svc('    ports:\n      - "8080:80"\n      - 127.0.0.1:53:53/udp\n      - 9000\n'), ['web 8080 → 80 host', 'web 53 → 53/udp host', 'web 9000 internal']],
    ['inline list', svc('    ports: ["8080:80", "90"]\n'), ['web 8080 → 80 host', 'web 90 internal']],
    ['long form', svc('    ports:\n      - target: 80\n        published: "18100"\n        protocol: tcp\n        mode: ingress\n'), ['web 18100 → 80 host']],
    ['long form, mode first', svc('    ports:\n      - mode: ingress\n        target: 80\n        published: 18100\n'), ['web 18100 → 80 host']],
    ['long form, not published', svc('    ports:\n      - target: 53\n        protocol: udp\n'), ['web 53/udp internal']],
    ['flow map', svc('    ports:\n      - {target: 80, published: 8080}\n'), ['web 8080 → 80 host']],
    ['mixed, then another key', svc('    ports:\n      - target: 80\n        published: 81\n      - "90:90"\n    restart: always\n  db:\n    ports:\n      - 5432\n'), ['web 81 → 80 host', 'web 90 → 90 host', 'db 5432 internal']],
    ['items not indented', svc('    ports:\n    - "80:80"\n    - target: 81\n      published: 82\n    restart: always\n'), ['web 80 → 80 host', 'web 82 → 81 host']],
    ['comments and other top-level keys', `${svc('    ports: # public\n      # old: "1:1"\n      - "80:80" # http\n')}networks:\n  a:\n    ports:\n      - 1\n`, ['web 80 → 80 host']],
    ['Windows line endings', svc('    ports:\n      - "80:80" # http\n').replaceAll('\n', '\r\n'), ['web 80 → 80 host']],
    ['empty', '', []]
  ];
  for (const [name, yaml, want] of cases) it(name, () => expect(show(yaml)).toEqual(want));
});
