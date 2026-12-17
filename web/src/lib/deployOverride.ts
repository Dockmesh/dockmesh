import { api, ApiError, type ComposeKeyWarning, type StackDirMount } from '$lib/api';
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
// and starts to apply settings that were ignored so far. Any other error
// returns false.
export async function confirmNowApplied(err: unknown, name: string): Promise<boolean> {
  if (!(err instanceof ApiError) || err.status !== 409 || err.body?.code !== 'settings_now_apply') return false;
  const settings = (err.body.settings as ComposeKeyWarning[] | undefined) ?? [];
  return confirm.ask({
    title: m.stacks_now_applied_title({ name }),
    message: m.stacks_now_applied_message({ settings: summarizeKeyWarnings(settings) }),
    body: m.stacks_now_applied_body(),
    confirmLabel: m.stacks_now_applied_confirm(),
    danger: true
  });
}
