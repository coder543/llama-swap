<script lang="ts">
  import ActivityView from "../components/ActivityView.svelte";
  import CapacityUsage from "../components/CapacityUsage.svelte";
  import { capacityTotal, dynamicCapacity } from "../stores/api";
</script>

{#if $capacityTotal > 0 || $dynamicCapacity}
  <div class="mb-4 rounded-xl border bg-card px-4 py-3">
    <CapacityUsage />
  </div>
{/if}

<ActivityView />
