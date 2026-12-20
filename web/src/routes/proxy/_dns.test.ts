import { describe, expect, it } from 'vitest';
import type { ProxyDNSProvider, ProxyDNSProviderKind } from '$lib/api';
import { expiryState, formFields, isWildcardHost, markedOptional, toDNSForm, toDNSInput } from './_dns';

const cloudflare: ProxyDNSProviderKind = {
  key: 'cloudflare',
  label: 'Cloudflare',
  token_help: 'Zone.DNS:Edit',
  fields: [
    { key: 'api_token', label: 'API token', help: '', secret: true, required: true },
    { key: 'zone_token', label: 'Zone token', help: '', secret: true, required: false }
  ]
};
const route53: ProxyDNSProviderKind = {
  key: 'route53',
  label: 'Route 53',
  token_help: '',
  fields: [
    { key: 'region', label: 'Region', help: '', secret: false, required: false },
    { key: 'access_key_id', label: 'Access key ID', help: '', secret: false, required: true },
    { key: 'secret_access_key', label: 'Secret access key', help: '', secret: true, required: true }
  ]
};

const stored: ProxyDNSProvider = {
  id: 4,
  name: 'aws',
  provider: 'route53',
  config: { region: 'eu-central-1', access_key_id: 'AKIA1' },
  secrets_set: ['secret_access_key'],
  zone: 'example.com',
  wildcards: ['*.example.com'],
  resolvers: ['1.1.1.1'],
  expires_at: '2027-03-01T00:00:00Z',
  secret_changed_by: 'marcel',
  secret_changed_at: '2026-12-01T10:00:00Z',
  used_by: []
};

describe('dns provider form', () => {
  it('never prefills secrets and keeps them when left empty', () => {
    const f = toDNSForm(stored, 'cloudflare');
    expect(f.provider).toBe('route53');
    expect(f.secrets).toEqual({});
    expect(f.expires).toBe('2027-03-01');
    expect(toDNSInput(f, route53)).toEqual({
      name: 'aws',
      provider: 'route53',
      config: { region: 'eu-central-1', access_key_id: 'AKIA1' },
      secrets: {},
      zone: 'example.com',
      wildcards: ['*.example.com'],
      resolvers: ['1.1.1.1'],
      expires_at: '2027-03-01T00:00:00Z'
    });
  });

  it('sends only the fields of the chosen kind', () => {
    const f = toDNSForm(null, 'route53');
    f.config.region = 'us-east-1';
    f.provider = 'cloudflare';
    f.name = ' cf ';
    f.secrets.api_token = 'tok';
    f.secrets.zone_token = '  ';
    f.wildcards = '*.a.example\n\n*.b.example, *.a.example';
    const in_ = toDNSInput(f, cloudflare);
    expect(in_.name).toBe('cf');
    expect(in_.config).toEqual({});
    expect(in_.secrets).toEqual({ api_token: 'tok' });
    expect(in_.wildcards).toEqual(['*.a.example', '*.b.example']);
    expect(in_.expires_at).toBeNull();
  });

  it('sends only the fields of the sign-in method', () => {
    const ovh: ProxyDNSProviderKind = {
      key: 'ovh',
      label: 'OVHcloud',
      token_help: '',
      methods: [
        { key: 'oauth2', label: 'Service account', token_help: '' },
        { key: 'application_key', label: 'Application key', token_help: '' }
      ],
      fields: [
        { key: 'endpoint', label: 'Endpoint', help: '', secret: false, required: true },
        { key: 'client_id', label: 'Client ID', help: '', secret: false, required: true, method: 'oauth2' },
        { key: 'client_secret', label: 'Client secret', help: '', secret: true, required: true, method: 'oauth2' },
        { key: 'application_key', label: 'Application key', help: '', secret: false, required: true, method: 'application_key' },
        { key: 'consumer_key', label: 'Consumer key', help: '', secret: true, required: true, method: 'application_key' }
      ]
    };
    const f = toDNSForm(null, 'ovh');
    expect(formFields(f, ovh).map((x) => x.key)).toEqual(['endpoint', 'client_id', 'client_secret']);
    f.name = 'ovh';
    f.config = { endpoint: 'ovh-eu', client_id: 'id', application_key: 'ak' };
    f.secrets = { client_secret: 's', consumer_key: 'ck' };
    expect(toDNSInput(f, ovh)).toMatchObject({ config: { endpoint: 'ovh-eu', client_id: 'id' }, secrets: { client_secret: 's' } });
    f.method = 'application_key';
    expect(toDNSInput(f, ovh)).toMatchObject({ config: { endpoint: 'ovh-eu', application_key: 'ak' }, secrets: { consumer_key: 'ck' } });
  });
});

describe('expiry', () => {
  const now = Date.parse('2026-12-19T12:00:00Z');
  it.each([
    [undefined, 'none'],
    ['garbage', 'none'],
    ['2026-12-01T00:00:00Z', 'past'],
    ['2026-12-30T00:00:00Z', 'soon'],
    ['2027-02-01T00:00:00Z', 'ok']
  ] as const)('%s → %s', (at, want) => {
    expect(expiryState(at, now)).toBe(want);
  });
});

describe('wildcard host', () => {
  it('detects a wildcard', () => {
    expect(isWildcardHost('*.example.com')).toBe(true);
    expect(isWildcardHost('app.example.com')).toBe(false);
  });
});

describe('optional label', () => {
  it('detects a label that already says optional', () => {
    expect(markedOptional('Zone token (optional)')).toBe(true);
    expect(markedOptional('Zone token')).toBe(false);
  });
});
