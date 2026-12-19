import { describe, expect, it } from 'vitest';
import type { ProxyCertificate } from '$lib/api';
import { certCovers, certFormError, nameCovers, sortForHost, toCertForm, toCertInput } from './_certs';

const cert = (id: number, name: string, domains: string[]): ProxyCertificate => ({
  id,
  name,
  domains,
  subject: '',
  issuer: 'Home CA',
  chain: 1,
  self_signed: false,
  not_before: '2026-01-01T00:00:00Z',
  not_after: '2027-01-01T00:00:00Z',
  fingerprint: 'ab',
  key_changed_by: 'marcel',
  key_changed_at: '2026-12-01T10:00:00Z',
  used_by: []
});

describe('name coverage', () => {
  it.each([
    ['app.example.com', 'app.example.com', true],
    ['APP.example.com', 'app.EXAMPLE.com', true],
    ['*.example.com', 'app.example.com', true],
    ['*.example.com', 'example.com', false],
    ['*.example.com', 'a.b.example.com', false],
    ['*.example.com', '*.example.com', true],
    ['app.example.com', '*.example.com', false],
    ['*.example.com', 'app.example.org', false],
    ['', 'app.example.com', false]
  ] as const)('%s covers %s: %s', (name, host, want) => {
    expect(nameCovers(name, host)).toBe(want);
  });

  it('needs the www name too when www redirects', () => {
    expect(certCovers(cert(1, 'a', ['example.com']), 'example.com', true)).toBe(false);
    expect(certCovers(cert(1, 'a', ['example.com', 'www.example.com']), 'example.com', true)).toBe(true);
    expect(certCovers(cert(1, 'a', ['example.com', '*.example.com']), 'example.com', true)).toBe(true);
    expect(certCovers(cert(1, 'a', ['example.com']), 'example.com')).toBe(true);
  });

  it('sorts covering certificates first, then by name', () => {
    const list = [cert(1, 'b-other', ['other.org']), cert(2, 'z-wild', ['*.example.com']), cert(3, 'a-other', ['x.org']), cert(4, 'm-app', ['app.example.com'])];
    expect(sortForHost(list, 'app.example.com').map((x) => [x.cert.id, x.covers])).toEqual([
      [4, true],
      [2, true],
      [3, false],
      [1, false]
    ]);
  });
});

describe('certificate form', () => {
  it('starts empty and never carries the key', () => {
    expect(toCertForm(cert(1, 'home', ['a.lan']))).toEqual({ name: 'home', certificate: '', privateKey: '' });
  });

  it('leaves out an empty certificate and key', () => {
    expect(toCertInput({ name: ' home ', certificate: '  ', privateKey: '' })).toEqual({ name: 'home' });
    expect(toCertInput({ name: 'home', certificate: ' PEM \n\n', privateKey: 'KEY' })).toEqual({ name: 'home', certificate: 'PEM\n', private_key: 'KEY\n' });
  });

  it.each([
    [{ name: '', certificate: 'c', privateKey: 'k' }, false, 'name'],
    [{ name: 'n', certificate: '', privateKey: 'k' }, false, 'certificate'],
    [{ name: 'n', certificate: 'c', privateKey: '' }, false, 'key'],
    [{ name: 'n', certificate: 'c', privateKey: 'k' }, false, ''],
    [{ name: 'n', certificate: '', privateKey: '' }, true, ''],
    [{ name: 'n', certificate: 'c', privateKey: '' }, true, ''],
    [{ name: 'n', certificate: '', privateKey: 'k' }, true, 'key_without_cert']
  ] as const)('%o editing=%s → %s', (f, editing, want) => {
    expect(certFormError({ ...f }, editing)).toBe(want);
  });
});
