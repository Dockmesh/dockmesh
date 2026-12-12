<script lang="ts">
  import { m } from '$lib/paraglide/messages.js';
  import { docsUrl } from '$lib/docs';
</script>

<a
  class="dm-pill dm-pill-info"
  href={docsUrl('features/swarm')}
  target="_blank"
  rel="noopener"
  title={m.swarm_preview_tip()}
  aria-label="{m.swarm_preview_badge()}: {m.swarm_preview_tip()}"
  data-testid="swarm-preview-badge"
  onclick={(e) => e.stopPropagation()}>{m.swarm_preview_badge()}</a
>
