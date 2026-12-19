<script lang="ts">
  // The Delta logomark from delta.dev/brand, sized like a kit-ui harness icon.
  interface Props {
    size?: number;
    label?: string;
  }

  let { size = 16, label = "Delta" }: Props = $props();
</script>

<svg
  width={size}
  height={size}
  viewBox="0 0 16 16"
  fill="currentColor"
  role="img"
  aria-label={label}
>
  <path
    fill-rule="evenodd"
    clip-rule="evenodd"
    d="M7.64537 2.49641C7.76318 2.29238 7.98089 2.16669 8.2165 2.16669C8.45211 2.16669 8.66983 2.29238 8.78763 2.49641L14.7619 12.8441C14.8797 13.0482 14.8797 13.2996 14.7619 13.5036C14.6441 13.7077 14.4264 13.8334 14.1908 13.8334H4.77277C4.53716 13.8334 4.31945 13.7077 4.20164 13.5036C4.08384 13.2996 4.08384 13.0482 4.20164 12.8441L8.2165 5.8902L11.5372 11.6418H7.42632L7.991 10.6638H9.84316L8.2165 7.84633L5.32457 12.8553H13.639L8.2165 3.46333L2.22936 13.8334H1.10001L7.64537 2.49641Z"
  />
</svg>
