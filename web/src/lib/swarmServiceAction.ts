import { api, ApiError, type SwarmService } from '$lib/api';
import { confirm } from '$lib/stores/confirm.svelte';
import { toast } from '$lib/stores/toast.svelte';
import { m } from '$lib/paraglide/messages.js';

/** Asks, then rolls a service of a Dockmesh stack back or resumes its
 * paused update. busy wraps the request only. Reports whether it ran. */
export async function swarmServiceAction(stack: string, s: SwarmService, action: 'rollback' | 'resume', busy: (on: boolean) => void): Promise<boolean> {
  const rollback = action === 'rollback';
  const ok = await confirm.ask({
    title: rollback ? m.cl_svc_rollback_title({ name: s.name }) : m.cl_svc_resume_title({ name: s.name }),
    message: rollback ? m.cl_svc_rollback_msg() : m.cl_svc_resume_msg(),
    body: s.update_message || undefined,
    confirmLabel: rollback ? m.cl_svc_rollback() : m.cl_svc_resume(),
    danger: rollback
  });
  if (!ok) return false;
  busy(true);
  try {
    await api.stacks.swarmServiceAction(stack, s.name.slice(stack.length + 1), action);
    toast.success(rollback ? m.cl_svc_rollback_done({ name: s.name }) : m.cl_svc_resume_done({ name: s.name }));
    return true;
  } catch (e) {
    toast.error(rollback ? m.cl_svc_rollback_failed() : m.cl_svc_resume_failed(), e instanceof ApiError ? e.message : undefined);
    return false;
  } finally {
    busy(false);
  }
}
