import {
  Bug,
  Check,
  ChevronRight,
  CircleX,
  Copy,
  Info,
  Pause,
  Play,
  Search,
  TriangleAlert,
  X,
  type LucideIcon,
} from "lucide-react";
import { useEffect, useMemo, useRef, useState } from "react";
import { LEVELS, url, usePoll, type Level, type LogRow, type Logs } from "./api";
import { ErrorNote } from "./App";
import { RangeFilter, ServiceFilter } from "./Filters";
import { formatInterval, formatLogTime, formatMs } from "./format";
import { navigate, type Route } from "./route";

const PAGE = 100;
const MAX_ROWS = 1000;
/** More than fits into a row. Drawing all of a long message is slow. */
const MAX_PREVIEW = 500;

const LEVEL_ICONS: Record<Level, { icon: LucideIcon; color: string }> = {
  ERROR: { icon: CircleX, color: "text-critical" },
  WARN: { icon: TriangleAlert, color: "text-warning" },
  INFO: { icon: Info, color: "text-accent" },
  DEBUG: { icon: Bug, color: "text-muted" },
};

export function LogsTab({ route, services }: { route: Route; services: string[] }) {
  const { range, service, level, search, trace, from, to } = route;
  const fixed = from !== "" && to !== "";
  const [live, setLive] = useState(true);
  const [limit, setLimit] = useState(PAGE);
  const [open, setOpen] = useState<ReadonlySet<string>>(new Set());

  // Start at the top again when a filter changes.
  const filterKey = JSON.stringify([range, service, level, search, trace, from, to]);
  const [shownKey, setShownKey] = useState(filterKey);
  if (shownKey !== filterKey) {
    setShownKey(filterKey);
    setLimit(PAGE);
    setOpen(new Set());
  }

  const { data, error, stale } = usePoll<Logs>(
    url("/v1/logs", { ...(fixed ? { from, to } : { range }), service, level, q: search, trace_id: trace, limit }),
    live && !fixed ? 2000 : 0,
  );
  const rows = useMemo(() => withKeys(data?.logs ?? []), [data]);

  function toggle(key: string) {
    const next = new Set(open);
    if (!next.delete(key)) {
      next.add(key);
      setLive(false); // new rows would push away what is being read
    }
    setOpen(next);
  }

  return (
    <>
      <div className="flex flex-wrap items-center gap-2">
        <RangeFilter value={range} disabled={fixed} />
        <ServiceFilter value={service} services={services} />
        <select
          className="control"
          aria-label="Level"
          value={level}
          onChange={(e) => navigate({ level: e.target.value })}
        >
          <option value="">All levels</option>
          {LEVELS.map((name) => (
            <option key={name}>{name}</option>
          ))}
        </select>
        <SearchBox value={search} />
        <button
          type="button"
          className="button"
          disabled={fixed}
          aria-pressed={live && !fixed}
          onClick={() => setLive(!live)}
        >
          {live && !fixed ? <Pause className="size-4" aria-hidden /> : <Play className="size-4" aria-hidden />}
          {live && !fixed ? "Pause" : "Go live"}
        </button>
      </div>

      {(fixed || trace) && (
        <div className="flex flex-wrap gap-2">
          {fixed && (
            <Chip label={formatInterval(Date.parse(from), Date.parse(to))} onRemove={() => navigate({ from: "", to: "" })} />
          )}
          {trace && <Chip label={`Trace ${trace}`} onRemove={() => navigate({ trace: "" })} />}
        </div>
      )}

      {error && <ErrorNote>Cannot load logs: {error}.</ErrorNote>}

      {data && (
        <section aria-label="Logs" className={`card transition-opacity ${stale ? "opacity-60" : ""}`}>
          {rows.length === 0 && <p className="p-4 text-muted">No logs match these filters.</p>}
          <ul>
            {rows.map(({ key, row }) => (
              <LogItem key={key} row={row} open={open.has(key)} onToggle={() => toggle(key)} />
            ))}
          </ul>
          {data.has_more && (
            <div className="flex items-center gap-3 border-t border-line p-3 text-muted">
              {limit < MAX_ROWS ? (
                <button
                  type="button"
                  className="button text-ink"
                  onClick={() => {
                    setLive(false);
                    setLimit(limit === PAGE ? 300 : MAX_ROWS);
                  }}
                >
                  Show more
                </button>
              ) : (
                "Older logs are hidden. Narrow the filters to see them."
              )}
              Newest {rows.length} shown
            </div>
          )}
        </section>
      )}
    </>
  );
}

/** Logs have no ID, so identical ones are told apart by counting from the oldest. */
export function withKeys(rows: LogRow[]): { key: string; row: LogRow }[] {
  const seen = new Map<string, number>();
  return rows
    .toReversed()
    .map((row) => {
      const base = JSON.stringify([row.timestamp, row.service_name, row.span_id, row.message]);
      const n = seen.get(base) ?? 0;
      seen.set(base, n + 1);
      return { key: `${base}${n}`, row };
    })
    .toReversed();
}

function SearchBox({ value }: { value: string }) {
  const [text, setText] = useState(value);
  const sent = useRef(value);
  useEffect(() => {
    if (value === sent.current) return; // this box caused the change
    sent.current = value; // a link did
    setText(value);
  }, [value]);
  useEffect(() => {
    if (text === sent.current) return;
    const timer = setTimeout(() => {
      sent.current = text;
      navigate({ search: text }, true);
    }, 300);
    return () => clearTimeout(timer);
  }, [text]);
  return (
    <label className="relative min-w-48 flex-1">
      <Search className="absolute top-2.5 left-2.5 size-4 text-muted" aria-hidden />
      <input
        type="search"
        className="control w-full pl-8"
        placeholder="Search messages and metadata"
        aria-label="Search messages and metadata"
        value={text}
        onChange={(e) => setText(e.target.value)}
      />
    </label>
  );
}

function Chip({ label, onRemove }: { label: string; onRemove: () => void }) {
  return (
    <span className="card flex max-w-full items-center gap-1 py-1 pr-1 pl-3">
      <span className="truncate">{label}</span>
      <button type="button" className="rounded p-1 hover:bg-hover" aria-label={`Remove filter: ${label}`} onClick={onRemove}>
        <X className="size-3.5" aria-hidden />
      </button>
    </span>
  );
}

function LogItem({ row, open, onToggle }: { row: LogRow; open: boolean; onToggle: () => void }) {
  const { icon: Icon, color } = LEVEL_ICONS[row.level];
  return (
    <li className="border-b border-line last:border-b-0">
      <button
        type="button"
        aria-expanded={open}
        onClick={onToggle}
        className="grid w-full grid-cols-[1rem_10rem_4.5rem_1fr] items-center gap-x-3 px-3 py-1.5 text-left hover:bg-hover md:grid-cols-[1rem_10rem_4.5rem_9rem_1fr]"
      >
        <ChevronRight className={`size-4 text-muted transition-transform ${open ? "rotate-90" : ""}`} aria-hidden />
        <time className="text-muted tabular-nums" dateTime={row.timestamp}>
          {formatLogTime(row.timestamp)}
        </time>
        <span className="flex items-center gap-1.5">
          <Icon className={`size-4 shrink-0 ${color}`} aria-hidden />
          {row.level}
        </span>
        <span className="truncate text-muted">{row.service_name}</span>
        <span className="col-span-full truncate font-mono text-[13px] max-md:pl-7 md:col-span-1">{row.message.slice(0, MAX_PREVIEW)}</span>
      </button>
      {open && <LogDetails row={row} />}
    </li>
  );
}

const TRACE_MARGIN = 15 * 60_000;

/** Shows the whole trace, which may reach beyond the current time range. */
function showTrace(row: LogRow) {
  const time = Date.parse(row.timestamp);
  navigate({
    trace: row.trace_id ?? "",
    from: new Date(time - TRACE_MARGIN).toISOString(),
    to: new Date(time + TRACE_MARGIN).toISOString(),
    service: "",
    level: "",
    search: "",
  });
}

function LogDetails({ row }: { row: LogRow }) {
  const fields: [string, string | null][] = [
    ["Service", row.service_name],
    ["Duration", row.duration_ms === null ? null : formatMs(row.duration_ms)],
    ["Trace", row.trace_id],
    ["Span", row.span_id],
  ];
  return (
    <div className="flex flex-col gap-3 border-t border-line bg-page px-4 py-3 md:pl-10">
      <p className="max-h-96 overflow-auto font-mono text-[13px] break-words whitespace-pre-wrap">{row.message}</p>
      <dl className="flex flex-wrap gap-x-6 gap-y-1">
        {fields.map(
          ([name, value]) =>
            value && (
              <div key={name} className="flex min-w-0 gap-1.5">
                <dt className="text-muted">{name}</dt>
                <dd className="min-w-0 break-all">{value}</dd>
              </div>
            ),
        )}
      </dl>
      {row.metadata ? (
        <pre className="card max-h-96 overflow-auto p-3 font-mono text-[13px]">
          {JSON.stringify(row.metadata, null, 2)}
        </pre>
      ) : (
        <p className="text-muted">No metadata</p>
      )}
      <div className="flex gap-2">
        {row.trace_id && (
          <button
            type="button"
            className="button"
            onClick={() => showTrace(row)}
          >
            Show logs of this trace
          </button>
        )}
        <CopyButton text={JSON.stringify(row, null, 2)} />
      </div>
    </div>
  );
}

function CopyButton({ text }: { text: string }) {
  const [copied, setCopied] = useState(false);
  // Browsers only offer the clipboard over HTTPS and on localhost.
  if (!navigator.clipboard) return null;
  return (
    <button
      type="button"
      className="button"
      onClick={() => void navigator.clipboard.writeText(text).then(() => setCopied(true))}
    >
      {copied ? <Check className="size-4" aria-hidden /> : <Copy className="size-4" aria-hidden />}
      {copied ? "Copied" : "Copy JSON"}
    </button>
  );
}
