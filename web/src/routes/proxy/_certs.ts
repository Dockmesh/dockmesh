import type { ProxyCertificate, ProxyCertificateInput } from '$lib/api';

export interface CertForm {
  name: string;
  certificate: string;
  privateKey: string;
}

export const toCertForm = (c: ProxyCertificate | null): CertForm => ({ name: c?.name ?? '', certificate: '', privateKey: '' });

// toCertInput leaves out an empty certificate or key: on a change that
// keeps the stored one.
export function toCertInput(f: CertForm): ProxyCertificateInput {
  const out: ProxyCertificateInput = { name: f.name.trim() };
  if (f.certificate.trim()) out.certificate = f.certificate.trim() + '\n';
  if (f.privateKey.trim()) out.private_key = f.privateKey.trim() + '\n';
  return out;
}

export type CertFormError = '' | 'name' | 'certificate' | 'key' | 'key_without_cert';

export function certFormError(f: CertForm, editing: boolean): CertFormError {
  if (!f.name.trim()) return 'name';
  const cert = !!f.certificate.trim();
  const key = !!f.privateKey.trim();
  if (!editing && !cert) return 'certificate';
  if (!editing && !key) return 'key';
  if (editing && key && !cert) return 'key_without_cert';
  return '';
}

// A wildcard name covers exactly one label: *.example.com covers
// a.example.com but neither example.com nor a.b.example.com.
export function nameCovers(name: string, host: string): boolean {
  const n = name.trim().toLowerCase();
  const h = host.trim().toLowerCase();
  if (!n || !h) return false;
  if (n === h) return true;
  if (!n.startsWith('*.') || h.startsWith('*.')) return false;
  const dot = h.indexOf('.');
  return dot > 0 && h.slice(dot + 1) === n.slice(2);
}

export function certCovers(c: Pick<ProxyCertificate, 'domains'>, host: string, www = false): boolean {
  const covers = (h: string) => c.domains.some((d) => nameCovers(d, h));
  return covers(host) && (!www || covers(`www.${host.trim()}`));
}

// Certificates that cover the host first, then by name.
export function sortForHost(certs: ProxyCertificate[], host: string, www = false): Array<{ cert: ProxyCertificate; covers: boolean }> {
  return certs
    .map((cert) => ({ cert, covers: certCovers(cert, host, www) }))
    .sort((a, b) => Number(b.covers) - Number(a.covers) || a.cert.name.localeCompare(b.cert.name));
}
