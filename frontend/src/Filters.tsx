import { navigate, RANGES } from "./route";

export function RangeFilter({ value, disabled }: { value: string; disabled?: boolean }) {
  return (
    <select
      className="control disabled:opacity-50"
      aria-label="Time range"
      value={value}
      disabled={disabled}
      onChange={(e) => navigate({ range: e.target.value })}
    >
      {RANGES.map((r) => (
        <option key={r.value} value={r.value}>
          Last {r.label}
        </option>
      ))}
    </select>
  );
}

export function ServiceFilter({ value, services }: { value: string; services: string[] }) {
  // A linked service may not be in the list, for example while it loads.
  const options = !value || services.includes(value) ? services : [value, ...services];
  return (
    <select
      className="control max-w-56"
      aria-label="Service"
      value={value}
      onChange={(e) => navigate({ service: e.target.value })}
    >
      <option value="">All services</option>
      {options.map((name) => (
        <option key={name} value={name}>
          {name}
        </option>
      ))}
    </select>
  );
}
