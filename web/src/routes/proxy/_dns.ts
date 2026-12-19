import type { ProxyDNSField, ProxyDNSProvider, ProxyDNSProviderInput, ProxyDNSProviderKind } from '$lib/api';
import { fromLines, lines } from './_options';

// Editable form of a DNS provider. Secret values are write-only: the form
// starts them empty and an empty value keeps the stored one on save.
export interface DNSForm {
  name: string;
  provider: string;
  // method is the sign-in method of providers that have several; empty
  // means the kind's default.
  method: string;
  config: Record<string, string>;
  secrets: Record<string, string>;
  zone: string;
  wildcards: string;
  resolvers: string;
  expires: string;
}

export const EXPIRY_WARN_DAYS = 14;
const DAY = 86_400_000;

export function toDNSForm(p: ProxyDNSProvider | null, provider: string): DNSForm {
  return {
    name: p?.name ?? '',
    provider: p?.provider ?? provider,
    method: p?.method ?? '',
    config: { ...(p?.config ?? {}) },
    secrets: {},
    zone: p?.zone ?? '',
    wildcards: lines(p?.wildcards),
    resolvers: lines(p?.resolvers),
    expires: p?.expires_at ? p.expires_at.slice(0, 10) : ''
  };
}

export function formMethod(f: DNSForm, kind: ProxyDNSProviderKind | undefined): string {
  const methods = kind?.methods ?? [];
  return methods.some((m) => m.key === f.method) ? f.method : (methods[0]?.key ?? '');
}

// formFields are the fields of the kind for the form's sign-in method.
export function formFields(f: DNSForm, kind: ProxyDNSProviderKind | undefined): ProxyDNSField[] {
  const method = formMethod(f, kind);
  return (kind?.fields ?? []).filter((fd) => !fd.method || fd.method === method);
}

// toDNSInput keeps only the fields of the chosen kind and sign-in method,
// so values typed for another one before switching are not sent.
export function toDNSInput(f: DNSForm, kind: ProxyDNSProviderKind | undefined): ProxyDNSProviderInput {
  const config: Record<string, string> = {};
  const secrets: Record<string, string> = {};
  for (const fd of formFields(f, kind)) {
    if (fd.secret) {
      const v = f.secrets[fd.key] ?? '';
      if (v.trim()) secrets[fd.key] = v;
    } else {
      const v = (f.config[fd.key] ?? '').trim();
      if (v) config[fd.key] = v;
    }
  }
  return {
    name: f.name.trim(),
    provider: f.provider,
    config,
    secrets,
    zone: f.zone.trim(),
    wildcards: fromLines(f.wildcards),
    resolvers: fromLines(f.resolvers),
    expires_at: f.expires ? `${f.expires}T00:00:00Z` : null
  };
}

export type ExpiryState = 'none' | 'ok' | 'soon' | 'past';

export function expiryState(expiresAt: string | undefined, now = Date.now()): ExpiryState {
  if (!expiresAt) return 'none';
  const t = Date.parse(expiresAt);
  if (Number.isNaN(t)) return 'none';
  if (t <= now) return 'past';
  return t - now < EXPIRY_WARN_DAYS * DAY ? 'soon' : 'ok';
}

// A host under a wildcard ("*.example.com") can only get its certificate
// by DNS challenge or from an uploaded wildcard certificate.
export const isWildcardHost = (host: string) => host.trim().startsWith('*.');

// Some provider field labels from the server already say "(optional)".
export const markedOptional = (label: string) => /\(optional\)\s*$/i.test(label);
