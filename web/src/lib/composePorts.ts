export interface Endpoint {
  service: string;
  /** "8080 → 80/udp" when published, else the container port. */
  port: string;
  mode: 'host' | 'internal';
}

const unquote = (s: string) => s.trim().replace(/^["']|["']$/g, '');

// "127.0.0.1:8080:80/tcp", "8080:80", "80"
function shortForm(service: string, spec: string): Endpoint {
  const mt = spec.match(/^(?:(?:[\d.]+|\[[\da-fA-F:]*\]):)?([\d-]+):([\d-]+)(?:\/(\w+))?$/);
  if (!mt) return { service, port: spec, mode: 'internal' };
  return { service, port: `${mt[1]} → ${mt[2]}${mt[3] ? `/${mt[3]}` : ''}`, mode: 'host' };
}

function longForm(service: string, f: Record<string, string>): Endpoint {
  const proto = f.protocol && f.protocol !== 'tcp' ? `/${f.protocol}` : '';
  if (!f.published) return { service, port: `${f.target ?? '?'}${proto}`, mode: 'internal' };
  return { service, port: `${f.published} → ${f.target ?? '?'}${proto}`, mode: 'host' };
}

const FIELD = /^([\w-]+)\s*:\s*(.*)$/;

function flowMap(s: string): Record<string, string> {
  const out: Record<string, string> = {};
  for (const part of s.replace(/^\{|\}$/g, '').split(',')) {
    const f = part.trim().match(FIELD);
    if (f) out[f[1]] = unquote(f[2]);
  }
  return out;
}

/** The ports a compose file's services list, in short or long syntax. Reads
 * the usual block layout only; the server parses the file for real. */
export function parseEndpoints(yaml: string): Endpoint[] {
  const out: Endpoint[] = [];
  let inServices = false;
  let service = '';
  let portsIndent = -1;
  let fields: Record<string, string> | null = null;
  const flush = () => {
    if (fields) out.push(longForm(service, fields));
    fields = null;
  };
  for (const raw of yaml.split('\n')) {
    const line = raw.replace(/\s+#.*$|^\s*#.*$/, '').trimEnd();
    if (!line) continue;
    if (/^\S/.test(line)) {
      flush();
      inServices = /^services\s*:/.test(line);
      service = '';
      portsIndent = -1;
      continue;
    }
    if (!inServices) continue;
    const indent = line.length - line.trimStart().length;
    const text = line.trim();
    if (portsIndent >= 0) {
      const item = text.startsWith('-');
      if (indent > portsIndent || (item && indent === portsIndent)) {
        const body = item ? text.slice(1).trim() : text;
        if (item) flush();
        const f = body.match(/^["']/) ? null : body.match(/^([a-z_-]+)\s*:\s*(.*)$/);
        if (body.startsWith('{')) out.push(longForm(service, flowMap(body)));
        else if (f) (fields ??= {})[f[1]] = unquote(f[2]);
        else if (item && body) out.push(shortForm(service, unquote(body)));
        continue;
      }
      flush();
      portsIndent = -1;
    }
    const svc = line.match(/^ {2}([\w.-]+)\s*:$/);
    if (svc) {
      service = svc[1];
      continue;
    }
    const ports = service ? line.match(/^( {4})ports\s*:\s*(.*)$/) : null;
    if (!ports) continue;
    if (ports[2].startsWith('[')) {
      for (const p of ports[2].replace(/^\[|\]$/g, '').split(',')) if (p.trim()) out.push(shortForm(service, unquote(p)));
    } else {
      portsIndent = ports[1].length;
    }
  }
  flush();
  return out;
}
