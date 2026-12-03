<script lang="ts">
  import { m } from '$lib/paraglide/messages.js';
  import { DOCS_BASE } from '$lib/setupWizard';
</script>

<a
  class="dm-pill dm-pill-info"
  href="{DOCS_BASE}features/swarm"
  target="_blank"
  rel="noopener"
  title={m.swarm_preview_tip()}
  aria-label="{m.swarm_preview_badge()}: {m.swarm_preview_tip()}"
  data-testid="swarm-preview-badge"
  onclick={(e) => e.stopPropagation()}>{m.swarm_preview_badge()}</a
>
