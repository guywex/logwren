import { CircleX, Sparkles } from "lucide-react";
import { useEffect, useState, type ReactNode } from "react";
import { url, usePoll, type Overview, type PriceItem, type Savings, type Stats } from "./api";
import { ErrorNote } from "./App";
import { RangeFilter, ServiceFilter } from "./Filters";
import {
  formatBytes,
  formatCount,
  formatDay,
  formatDecimal,
  formatExact,
  formatMs,
  formatPercent,
  formatUSD,
} from "./format";
import { navigate, RANGES, type Route } from "./route";
import { TimeChart } from "./TimeChart";

export function OverviewTab({ route, services }: { route: Route; services: string[] }) {
  const { data, error, stale } = usePoll<Overview>(
    url("/v1/overview", { range: route.range, service: route.service }),
    5000,
  );
  const rangeLabel = RANGES.find((r) => r.value === route.range)?.label ?? route.range;

  return (
    <>
      <div className="flex flex-wrap gap-2">
        <RangeFilter value={route.range} />
        <ServiceFilter value={route.service} services={services} />
      </div>
      {error && <ErrorNote>Cannot load the overview: {error}.</ErrorNote>}
      <div className={`flex flex-col gap-4 transition-opacity ${stale ? "opacity-60" : ""}`}>
        <div className="grid gap-4 sm:grid-cols-2 lg:grid-cols-4">
          <Tile label="Requests" value={data ? formatCount(data.total.requests) : "–"}>
            {data &&
              `${formatDecimal(data.total.requests / seconds(data))} per second${route.service ? "" : ", with internal calls"}`}
          </Tile>
          <Tile label="Error rate" value={data ? formatPercent(data.total.errors, data.total.requests) : "–"}>
            {data && data.total.errors > 0 && (
              <>
                <CircleX className="size-4 text-critical" aria-hidden />
                {formatCount(data.total.errors)} failed
                <button
                  type="button"
                  className="ml-auto flex items-center gap-1 text-ink underline underline-offset-2"
                  onClick={() =>
                    navigate({
                      tab: "assistant",
                      question: `Why did requests${route.service ? ` to the service ${JSON.stringify(route.service.slice(0, 64))}` : ""} fail in the last ${rangeLabel}?`,
                    })
                  }
                >
                  <Sparkles className="size-3.5" aria-hidden />
                  Ask why
                </button>
              </>
            )}
            {data && data.total.errors === 0 && data.total.requests > 0 && "No failed requests"}
          </Tile>
          <Tile label="p95 latency" value={data ? formatMs(data.total.p95_ms) : "–"}>
            {data?.total.p95_ms != null && "95% of requests are faster"}
          </Tile>
          <SavingsTile />
        </div>
        {data && data.total.requests === 0 && <EmptyNote />}
        {data && <Charts data={data} />}
        {data && data.services.length > 0 && <ServiceTable data={data} selected={route.service} />}
      </div>
      <StorageLine />
    </>
  );
}

function seconds(data: Overview): number {
  return (Date.parse(data.to) - Date.parse(data.from)) / 1000;
}

function Tile({ label, value, children }: { label: string; value: string; children?: ReactNode }) {
  return (
    <div className="card flex flex-col gap-1 p-4">
      <h2 className="text-muted">{label}</h2>
      <p className="text-3xl font-semibold">{value}</p>
      <div className="flex min-h-5 items-center gap-1.5 text-muted">{children}</div>
    </div>
  );
}

function EmptyNote() {
  return (
    <p className="card p-4 text-muted">
      No requests in this time range. A request is a span of kind <code>SERVER</code>. Send some to{" "}
      <code>POST /v1/traces</code>, or start the demo traffic with <code>docker compose --profile demo up -d</code>.
    </p>
  );
}

function Charts({ data }: { data: Overview }) {
  const shared = {
    start: Date.parse(data.from),
    step: data.step_seconds * 1000,
    now: Date.parse(data.to),
    onSelect: (from: number, to: number) =>
      navigate({ tab: "logs", from: new Date(from).toISOString(), to: new Date(to).toISOString() }),
  };
  return (
    <>
      <TimeChart
        {...shared}
        title="Request volume"
        kind="bar"
        format={formatCount}
        series={[
          { label: "Failed", color: "var(--critical)", values: data.buckets.map((b) => b.errors) },
          { label: "Successful", color: "var(--accent)", values: data.buckets.map((b) => b.requests - b.errors) },
        ]}
      />
      <TimeChart
        {...shared}
        title="p95 latency"
        kind="line"
        format={formatMs}
        series={[{ label: "p95 latency", color: "var(--accent)", values: data.buckets.map((b) => b.p95_ms) }]}
      />
    </>
  );
}

function ServiceTable({ data, selected }: { data: Overview; selected: string }) {
  return (
    <section className="card overflow-x-auto" aria-label="Services">
      <table className="table-plain">
        <thead>
          <tr>
            <th>Service</th>
            <th className="text-right">Requests</th>
            <th className="text-right">Error rate</th>
            <th className="text-right">p95 latency</th>
          </tr>
        </thead>
        <tbody>
          {data.services.map((s) => (
            <tr key={s.service_name}>
              <td>
                <button
                  type="button"
                  className="min-w-32 text-left break-all underline decoration-axis underline-offset-2 hover:decoration-ink"
                  onClick={() => navigate({ service: s.service_name === selected ? "" : s.service_name })}
                >
                  {s.service_name}
                </button>
              </td>
              <td className="text-right tabular-nums">{formatExact(s.requests)}</td>
              <td className="text-right tabular-nums">{formatPercent(s.errors, s.requests)}</td>
              <td className="text-right tabular-nums">{formatMs(s.p95_ms)}</td>
            </tr>
          ))}
        </tbody>
      </table>
    </section>
  );
}

const SECONDS_PER_MONTH = 730 * 3600;

function SavingsTile() {
  const { data } = usePoll<Savings>("/v1/savings", 10_000);
  const total = useCounter(data?.total_usd, (data?.monthly_usd ?? 0) / SECONDS_PER_MONTH);
  return (
    <div className="card flex flex-col gap-1 p-4">
      <h2 className="text-muted">Estimated savings vs. Datadog</h2>
      <p className="text-3xl font-semibold">{total === undefined ? "–" : formatUSD(total, total < 100 ? 4 : 2)}</p>
      <div className="text-muted">
        {data?.since && (
          <>
            since {formatDay(data.since)}, about {formatUSD(data.monthly_usd)} a month
          </>
        )}
      </div>
      {data && (
        <details className="relative text-muted">
          <summary className="underline underline-offset-2">How this is calculated</summary>
          <div className="card absolute right-0 z-10 mt-2 flex w-full min-w-72 flex-col gap-2 p-4 shadow-md">
            <PriceTable title={data.since ? `Since ${formatDay(data.since)}` : "So far"} items={data.items} />
            <PriceTable title="Per month at the rate of the last hour" items={data.monthly_items} />
            <p>
              US{" "}
              <a className="underline" href={data.price_source} target="_blank" rel="noreferrer">
                list prices
              </a>{" "}
              with annual billing, read on {data.prices_as_of}. Not included: Datadog's fees per host and discounts, and
              the cost of the machine that runs logwren.
            </p>
          </div>
        </details>
      )}
    </div>
  );
}

function PriceTable({ title, items }: { title: string; items: PriceItem[] }) {
  return (
    <table className="w-full tabular-nums">
      <caption className="text-left font-medium text-ink">{title}</caption>
      <tbody>
        {items.map((item) => (
          <tr key={item.label} className="align-top">
            <td className="pr-2">
              {item.label}
              <br />
              {formatDecimal(item.quantity)} {item.unit} × {formatUSD(item.rate)}
            </td>
            <td className="text-right text-ink">{formatUSD(item.cost)}</td>
          </tr>
        ))}
      </tbody>
    </table>
  );
}

/** Counts up from the latest value between updates, and never goes back. */
export function useCounter(value: number | undefined, perSecond: number): number | undefined {
  const [shown, setShown] = useState<number>();
  useEffect(() => {
    if (value === undefined) return;
    const loaded = performance.now();
    const update = () =>
      setShown((old) => Math.max(old ?? 0, value + (perSecond * (performance.now() - loaded)) / 1000));
    update();
    const timer = setInterval(update, 1000);
    return () => clearInterval(timer);
  }, [value, perSecond]);
  return shown;
}

function StorageLine() {
  const { data } = usePoll<Stats>("/v1/stats", 10_000);
  if (!data) return null;
  const { storage, since_start: counters } = data;
  const dropped = counters.dropped_storage_cap + counters.dropped_write_error;
  return (
    <p className="flex flex-wrap items-center gap-x-4 gap-y-1 text-muted">
      <span className="flex items-center gap-2">
        Disk: {formatBytes(storage.disk_bytes)} of {formatBytes(storage.max_bytes)}
        <span className="h-2 w-24 overflow-hidden rounded-full bg-line" aria-hidden>
          <span
            className="block h-full rounded-full bg-accent"
            style={{ width: `${Math.min(100, (storage.disk_bytes / storage.max_bytes) * 100)}%` }}
          />
        </span>
      </span>
      <span>Since the server started:</span>
      <span>{formatBytes(storage.evicted_bytes)} deleted to stay under the limit</span>
      <span>{formatCount(counters.sampled_out)} DEBUG logs sampled out</span>
      <span>{formatCount(dropped)} events lost</span>
    </p>
  );
}
