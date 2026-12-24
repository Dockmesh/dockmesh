import { api, ApiError, noConfirmations, type ComposeKeyWarning, type Confirmations, type StackDirMount, type StackLink } from '$lib/api';
import { summarizeKeyWarnings } from '$lib/composeWarnings';
import { confirm } from '$lib/stores/confirm.svelte';
import { m } from '$lib/paraglide/messages.js';

// confirmOverride asks before a deploy that merges the stack's default
// environment override, since the Deploy button alone doesn't show it.
// It returns the override the user agreed to ('' for none), which the
// deploy then names explicitly so a default changed in the meantime is
// not applied unseen, or null when the user cancelled.
export async function confirmOverride(name: string): Promise<string | null> {
  const active = (await api.stacks.getEnvironments(name)).active;
  if (!active) return '';
  const ok = await confirm.ask({
    title: m.stacks_override_title({ env: active }),
    message: m.stacks_override_message({ name, env: active, file: `compose.${active}.yaml` }),
    body: m.stacks_override_body({ file: `compose.${active}.yaml` }),
    confirmLabel: m.stacks_override_confirm({ env: active })
  });
  return ok ? active : null;
}

// formatLinks lists links as "file → target".
export function formatLinks(links: StackLink[]): string {
  return links.map((l) => `${l.file} → ${l.target}`).join(', ');
}

// changedFiles lists the files changed outside Dockmesh, a link with the
// file it leads to.
export function changedFiles(files: string[], links: StackLink[] = []): string {
  return files.map((f) => formatLinks(links.filter((l) => l.file === f)) || f).join(', ');
}

// formatMounts lists mounts as "service: source → target".
export function formatMounts(mounts: StackDirMount[]): string {
  return mounts.map((x) => `${x.service}: ${x.source} → ${x.target}`).join(', ');
}

// confirmWritableMounts asks before deploying a stack whose services can
// rewrite the files the deploy reads; mounts are fetched when not given.
// The deploy is not refused, since existing stacks rely on such mounts.
export async function confirmWritableMounts(name: string, mounts?: StackDirMount[]): Promise<boolean> {
  const list = mounts ?? (await api.stacks.get(name)).writable_stack_dir_mounts ?? [];
  if (!list.length) return true;
  return confirm.ask({
    title: m.stacks_writable_title(),
    message: m.stacks_writable_message({ name, mounts: formatMounts(list) }),
    body: m.stacks_writable_body(),
    confirmLabel: m.stacks_writable_confirm()
  });
}

// confirmNowApplied asks after a deploy answered settings_now_apply: the
// compose engine takes over the stack's containers from the classic engine
// and starts to apply settings that were ignored so far. It returns the
// answer's settings_token when the user agreed, '' otherwise and for any
// other error.
export async function confirmNowApplied(err: unknown, name: string): Promise<string> {
  if (!(err instanceof ApiError) || err.status !== 409 || err.body?.code !== 'settings_now_apply') return '';
  const settings = (err.body.settings as ComposeKeyWarning[] | undefined) ?? [];
  const ok = await confirm.ask({
    title: m.stacks_now_applied_title({ name }),
    message: m.stacks_now_applied_message({ settings: summarizeKeyWarnings(settings) }),
    body: m.stacks_now_applied_body(),
    confirmLabel: m.stacks_now_applied_confirm(),
    danger: true
  });
  return ok ? String(err.body.settings_token ?? '') : '';
}

// retryConfirmed runs call until it succeeds. A 409 that askExternal or
// confirmNowApplied gets the user's OK for adds its token, and call runs
// again; a token the server already had means the list changed in a way the
// user can't confirm here, so that error is thrown like any other.
export async function retryConfirmed<T>(
  name: string,
  askExternal: (err: unknown) => Promise<string>,
  call: (c: Confirmations) => Promise<T>
): Promise<T> {
  const c = noConfirmations();
  for (;;) {
    try {
      return await call(c);
    } catch (err) {
      const ext = await askExternal(err);
      if (ext && !c.external.includes(ext)) {
        c.external.push(ext);
        continue;
      }
      const settings = ext ? '' : await confirmNowApplied(err, name);
      if (settings && settings !== c.settings) {
        c.settings = settings;
        continue;
      }
      throw err;
    }
  }
}
