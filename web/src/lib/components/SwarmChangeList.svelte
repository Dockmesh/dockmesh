<script lang="ts">
  import type { SwarmChangedService } from '$lib/api';
  import { changeText } from '$lib/swarmChanges';
  import { m } from '$lib/paraglide/messages.js';

  let { services }: { services: SwarmChangedService[] } = $props();
</script>

<table class="w-full text-xs border-collapse" data-testid="swarm-changes">
  <thead>
    <tr class="text-left text-[var(--fg-muted)] border-b border-[var(--border)]">
      <th class="py-1 pr-3 font-medium w-40">{m.swch_col_service()}</th>
      <th class="py-1 font-medium">{m.swch_col_changes()}</th>
    </tr>
  </thead>
  <tbody>
    {#each services as s (s.name)}
      <tr class="border-b border-[var(--border)] align-top">
        <td class="py-1 pr-3 dm-mono">{s.service}</td>
        <td class="py-1">
          {#each s.changes as c, i (i)}
            <span class="block dm-mono break-all">{c.field === 'spec' ? m.swch_spec_unknown() : c.field === 'unmarked' ? m.swch_unmarked() : changeText(c)}</span>
          {/each}
        </td>
      </tr>
    {/each}
  </tbody>
</table>
<p class="text-[11px] text-[var(--fg-muted)] mt-1">{m.swch_values_note()}</p>
