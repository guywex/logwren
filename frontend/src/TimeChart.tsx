import { ChartColumn, Table2 } from "lucide-react";
import { useEffect, useRef, useState, type KeyboardEvent, type PointerEvent } from "react";
import { formatDay, formatInterval, formatMinute } from "./format";
import { DAY, niceTicks, timeTicks } from "./scale";

export interface Series {
  label: string;
  /** A CSS color. */
  color: string;
  /** One value per time step. null means that there is no data. */
  values: (number | null)[];
}

interface Props {
  title: string;
  /** Bars are stacked from the first series upwards. */
  kind: "bar" | "line";
  /** Start of the first step, and the length of each, in milliseconds. */
  start: number;
  step: number;
  /** The last step goes on until later than this time. */
  now: number;
  series: Series[];
  format: (value: number) => string;
  onSelect?: (from: number, to: number) => void;
}

const HEIGHT = 200;
const MARGIN = { top: 10, right: 8, bottom: 24, left: 56 };
const GAP = 2;
const MAX_BAR = 24;

export function TimeChart({ title, kind, start, step, now, series, format, onSelect }: Props) {
  const [asTable, setAsTable] = useState(false);
  const count = series[0]?.values.length ?? 0;
  const interval = (i: number) =>
    formatInterval(start + i * step, start + (i + 1) * step) + (start + (i + 1) * step > now ? " (so far)" : "");

  return (
    <section className="card p-4" aria-label={title}>
      <div className="mb-2 flex flex-wrap items-center gap-x-4 gap-y-1">
        <h2 className="font-medium">{title}</h2>
        {series.length > 1 && (
          <ul className="flex gap-4 text-muted">
            {series.map((s) => (
              <li key={s.label} className="flex items-center gap-1.5">
                <span className="size-2.5 rounded-sm" style={{ background: s.color }} aria-hidden />
                {s.label}
              </li>
            ))}
          </ul>
        )}
        <button
          type="button"
          className="ml-auto rounded-md p-1.5 text-muted hover:bg-hover hover:text-ink"
          aria-label={asTable ? `Show ${title} as a chart` : `Show ${title} as a table`}
          onClick={() => setAsTable(!asTable)}
        >
          {asTable ? <ChartColumn className="size-4" aria-hidden /> : <Table2 className="size-4" aria-hidden />}
        </button>
      </div>
      {asTable ? (
        <div className="overflow-y-auto" style={{ height: HEIGHT }}>
          <table className="table-plain tabular-nums">
            <thead className="sticky top-0 bg-surface">
              <tr>
                <th>Time</th>
                {series.map((s) => (
                  <th key={s.label} className="text-right">
                    {s.label}
                  </th>
                ))}
              </tr>
            </thead>
            <tbody>
              {Array.from({ length: count }, (_, i) => count - 1 - i).map((i) => (
                <tr key={i}>
                  <td>{interval(i)}</td>
                  {series.map((s) => (
                    <td key={s.label} className="text-right">
                      {formatValue(s.values[i], format)}
                    </td>
                  ))}
                </tr>
              ))}
            </tbody>
          </table>
        </div>
      ) : (
        <Plot {...{ title, kind, start, step, series, format, onSelect, count, interval }} />
      )}
    </section>
  );
}

function formatValue(value: number | null | undefined, format: (v: number) => string): string {
  return value === null || value === undefined ? "–" : format(value);
}

function Plot({
  title,
  kind,
  start,
  step,
  series,
  format,
  onSelect,
  count,
  interval,
}: Omit<Props, "now"> & { count: number; interval: (i: number) => string }) {
  const box = useRef<HTMLDivElement>(null);
  const [width, setWidth] = useState(0);
  const [active, setActive] = useState<number>();

  useEffect(() => {
    if (!box.current) return;
    const observer = new ResizeObserver(([entry]) => entry && setWidth(entry.contentRect.width));
    observer.observe(box.current);
    return () => observer.disconnect();
  }, []);

  const plotWidth = Math.max(0, width - MARGIN.left - MARGIN.right);
  const bottom = HEIGHT - MARGIN.bottom;
  const slot = count > 0 ? plotWidth / count : 0;
  const totals = Array.from({ length: count }, (_, i) =>
    kind === "bar"
      ? series.reduce((sum, s) => sum + (s.values[i] ?? 0), 0)
      : Math.max(0, ...series.map((s) => s.values[i] ?? 0)),
  );
  const yTicks = niceTicks(Math.max(0, ...totals));
  const yMax = yTicks.at(-1) ?? 1;
  const height = (value: number) => (value / yMax) * (bottom - MARGIN.top);
  const center = (i: number) => MARGIN.left + (i + 0.5) * slot;
  const xTicks = timeTicks(start, start + count * step, Math.max(1, Math.floor(plotWidth / 80)));
  const selected = active !== undefined && active < count ? active : undefined;

  function onPointerMove(e: PointerEvent<SVGSVGElement>) {
    const i = Math.floor((e.clientX - e.currentTarget.getBoundingClientRect().left - MARGIN.left) / slot);
    setActive(i >= 0 && i < count ? i : undefined);
  }

  function select(i: number | undefined) {
    if (i !== undefined) onSelect?.(start + i * step, start + (i + 1) * step);
  }

  function onKeyDown(e: KeyboardEvent) {
    const last = count - 1;
    const next = {
      ArrowLeft: Math.max(0, (selected ?? count) - 1),
      ArrowRight: Math.min(last, (selected ?? -1) + 1),
      Home: 0,
      End: last,
    }[e.key];
    if (next !== undefined && count > 0) {
      e.preventDefault();
      setActive(next);
    } else if (e.key === "Enter") {
      select(selected);
    } else if (e.key === "Escape") {
      setActive(undefined);
    }
  }

  return (
    // The plot is one stop for the Tab key, and the arrow keys move inside it.
    // oxlint-disable-next-line jsx-a11y/no-noninteractive-element-interactions
    <div
      ref={box}
      className="relative"
      style={{ height: HEIGHT }}
      // oxlint-disable-next-line jsx-a11y/no-noninteractive-tabindex
      tabIndex={0}
      role="application"
      aria-label={`${title}. Use the arrow keys to read values${onSelect ? ", and Enter to open the logs" : ""}.`}
      onKeyDown={onKeyDown}
      onBlur={() => setActive(undefined)}
    >
      {width > 0 && (
        <svg
          width={width}
          height={HEIGHT}
          className={onSelect && selected !== undefined ? "cursor-pointer" : ""}
          onPointerMove={onPointerMove}
          onPointerLeave={() => setActive(undefined)}
          onClick={() => select(selected)}
          aria-hidden
        >
          {yTicks.map((tick) => (
            <g key={tick}>
              <line
                x1={MARGIN.left}
                x2={width - MARGIN.right}
                y1={bottom - height(tick)}
                y2={bottom - height(tick)}
                stroke={tick === 0 ? "var(--axis)" : "var(--line)"}
              />
              <text
                x={MARGIN.left - 8}
                y={bottom - height(tick)}
                dy="0.32em"
                textAnchor="end"
                className="fill-muted text-xs tabular-nums"
              >
                {format(tick)}
              </text>
            </g>
          ))}
          {xTicks.ticks.map((tick) => {
            const x = MARGIN.left + ((tick - start) / step) * slot;
            if (x < MARGIN.left + 16 || x > width - 24) return null; // would be cut off
            return (
              <text key={tick} x={x} y={HEIGHT - 6} textAnchor="middle" className="fill-muted text-xs tabular-nums">
                {xTicks.step >= DAY || tick % DAY === 0 ? formatDay(tick) : formatMinute(tick)}
              </text>
            );
          })}
          {kind === "bar" ? (
            totals.map((_, i) => (
              <Bar
                key={i}
                x={center(i)}
                width={Math.min(MAX_BAR, Math.max(1, slot - GAP))}
                bottom={bottom}
                parts={series.map((s) => ({ color: s.color, height: height(s.values[i] ?? 0) }))}
                dimmed={selected !== undefined && selected !== i}
              />
            ))
          ) : (
            <>
              {selected !== undefined && (
                <line x1={center(selected)} x2={center(selected)} y1={MARGIN.top} y2={bottom} stroke="var(--axis)" />
              )}
              {series.map((s) => (
                <Line key={s.label} series={s} selected={selected} x={center} y={(v) => bottom - height(v)} />
              ))}
            </>
          )}
        </svg>
      )}
      {selected !== undefined && (
        <output
          className="card pointer-events-none absolute top-0 z-10 w-max px-3 py-2 shadow-md"
          style={
            center(selected) > width / 2
              ? { right: width - center(selected) + 14 }
              : { left: center(selected) + 14 }
          }
        >
          <p className="mb-1 text-muted">{interval(selected)}</p>
          {series.map((s) => (
            <p key={s.label} className="flex items-center gap-2">
              <span className="h-0.5 w-3" style={{ background: s.color }} aria-hidden />
              <strong className="tabular-nums">{formatValue(s.values[selected], format)}</strong>
              <span className="text-muted">{s.label}</span>
            </p>
          ))}
        </output>
      )}
    </div>
  );
}

interface Part {
  color: string;
  height: number;
}

interface BarProps {
  x: number;
  width: number;
  bottom: number;
  parts: Part[];
  dimmed: boolean;
}

/** Places the parts on top of each other, with a gap in between. */
function stack(parts: Part[], bottom: number) {
  const visible = parts.filter((p) => p.height > 0);
  const placed: { color: string; base: number; height: number }[] = [];
  let base = bottom;
  for (const [i, part] of visible.entries()) {
    // Even a single failed request among thousands must be visible.
    const height = Math.max(2, part.height - (i > 0 ? GAP : 0));
    placed.push({ color: part.color, base, height });
    base -= height + GAP;
  }
  return placed;
}

function Bar({ x, width, bottom, parts, dimmed }: BarProps) {
  const left = x - width / 2;
  return (
    <g opacity={dimmed ? 0.55 : 1}>
      {stack(parts, bottom).map(({ color, base, height }, i, all) => {
        const r = i === all.length - 1 ? Math.min(4, height, width / 2) : 0; // only the end is rounded
        return (
          <path
            key={color}
            fill={color}
            d={`M${left},${base}V${base - height + r}q0,${-r} ${r},${-r}h${width - 2 * r}q${r},0 ${r},${r}V${base}Z`}
          />
        );
      })}
    </g>
  );
}

interface LineProps {
  series: Series;
  selected: number | undefined;
  x: (i: number) => number;
  y: (value: number) => number;
}

function Line({ series, selected, x, y }: LineProps) {
  const path = series.values
    .map((value, i) => {
      if (value === null) return ""; // leaves a gap
      const previous = series.values[i - 1];
      return `${previous === null || previous === undefined ? "M" : "L"}${x(i)},${y(value)}`;
    })
    .join("");
  // A point between two gaps has no line, so it needs a dot.
  const isolated = (i: number) => (series.values[i - 1] ?? null) === null && (series.values[i + 1] ?? null) === null;
  return (
    <>
      <path d={path} fill="none" stroke={series.color} strokeWidth={2} strokeLinejoin="round" strokeLinecap="round" />
      {series.values.map(
        (value, i) =>
          value !== null &&
          (i === selected || isolated(i)) && (
            <circle key={i} cx={x(i)} cy={y(value)} r={4} fill={series.color} stroke="var(--surface)" strokeWidth={2} />
          ),
      )}
    </>
  );
}
