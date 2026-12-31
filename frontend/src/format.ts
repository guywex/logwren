const LOCALE = "en-US";

const whole = new Intl.NumberFormat(LOCALE, { maximumFractionDigits: 0 });
const compact = new Intl.NumberFormat(LOCALE, { notation: "compact", maximumFractionDigits: 1 });
const decimal = new Intl.NumberFormat(LOCALE, { maximumFractionDigits: 2 });

/** Full below 10,000, then compact: 1,284 and 12.9K. */
export function formatCount(n: number): string {
  return n < 10_000 ? whole.format(n) : compact.format(n);
}

export function formatExact(n: number): string {
  return whole.format(n);
}

export function formatDecimal(n: number): string {
  return decimal.format(n);
}

export function formatMs(ms: number | null): string {
  if (ms === null) return "–";
  if (ms < 10) return `${decimal.format(ms)} ms`;
  if (ms < 1000) return `${whole.format(ms)} ms`;
  if (ms < 120_000) return `${decimal.format(ms / 1000)} s`;
  return ms < 7_200_000 ? `${decimal.format(ms / 60_000)} min` : `${decimal.format(ms / 3_600_000)} h`;
}

/** A share in percent. A small one never reads as zero, nor a large one as all. */
export function formatPercent(part: number, total: number): string {
  if (total === 0) return "–";
  const pct = (part / total) * 100;
  if (part > 0 && pct < 0.01) return "<0.01%";
  if (part < total && pct > 99.99) return ">99.99%";
  return `${decimal.format(pct)}%`;
}

export function formatBytes(bytes: number): string {
  const units = ["B", "KB", "MB", "GB", "TB"];
  let i = 0;
  while (bytes >= 1024 && i < units.length - 1) {
    bytes /= 1024;
    i++;
  }
  return `${bytes < 10 && i > 0 ? bytes.toFixed(1) : Math.round(bytes)} ${units[i]}`;
}

export function formatUSD(amount: number, digits = 2): string {
  return new Intl.NumberFormat(LOCALE, {
    style: "currency",
    currency: "USD",
    minimumFractionDigits: digits,
    maximumFractionDigits: digits,
  }).format(amount);
}

// All times are UTC, like in the database and in the assistant's answers.
const utc = (options: Intl.DateTimeFormatOptions) =>
  new Intl.DateTimeFormat(LOCALE, { timeZone: "UTC", hourCycle: "h23", ...options });
const dayFormat = utc({ month: "short", day: "numeric" });
const minuteFormat = utc({ hour: "2-digit", minute: "2-digit" });
const secondFormat = utc({ hour: "2-digit", minute: "2-digit", second: "2-digit" });
const milliFormat = utc({ hour: "2-digit", minute: "2-digit", second: "2-digit", fractionalSecondDigits: 3 });

export function formatDay(time: number | string): string {
  return dayFormat.format(new Date(time));
}

export function formatMinute(time: number): string {
  return minuteFormat.format(time);
}

/** For example "Jan 2 14:05:09.120". */
export function formatLogTime(time: string): string {
  const date = new Date(time);
  return `${dayFormat.format(date)} ${milliFormat.format(date)}`;
}

/** For example "Jan 2 14:05–14:10", with seconds for short intervals. */
export function formatInterval(from: number, to: number): string {
  const clock = to - from < 60_000 ? secondFormat : minuteFormat;
  const endDay = dayFormat.format(from) === dayFormat.format(to) ? "" : `${dayFormat.format(to)} `;
  return `${dayFormat.format(from)} ${clock.format(from)}–${endDay}${clock.format(to)}`;
}
