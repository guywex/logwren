import { describe, expect, it } from "vitest";
import { readLines, url, type LogRow } from "./api";
import { isSimpleMarkdown } from "./AssistantTab";
import { formatBytes, formatCount, formatInterval, formatLogTime, formatMs, formatPercent, formatUSD } from "./format";
import { withKeys } from "./LogsTab";
import { formatRoute, parseRoute } from "./route";
import { niceTicks, timeTicks } from "./scale";

it("does not parse Markdown that is nested too deeply", () => {
  const answer = "**The api-gateway failed.**\n\n- 1,501 errors in `orders`\n  - at 14:05\n1. Roll back *v2*.\n\n---\n";
  expect(isSimpleMarkdown(answer.repeat(10))).toBe(true);
  for (const text of [">".repeat(2000), "> ".repeat(2000), "- ".repeat(2000), "1. ".repeat(900), "*".repeat(5000), "*a ".repeat(2000), "[".repeat(3000), "a".repeat(9000)]) {
    expect(isSimpleMarkdown(`x\n\n${text}x`)).toBe(false);
  }
});

describe("format", () => {
  it("shortens large counts only", () => {
    expect([0, 1284, 9999, 12_900, 4_200_000].map(formatCount)).toEqual(["0", "1,284", "9,999", "12.9K", "4.2M"]);
  });
  it("never rounds a share to nothing or to everything", () => {
    expect(formatPercent(1, 1_000_000)).toBe("<0.01%");
    expect(formatPercent(999_999, 1_000_000)).toBe(">99.99%");
    expect(formatPercent(1, 3)).toBe("33.33%");
    expect(formatPercent(5, 5)).toBe("100%");
    expect(formatPercent(0, 0)).toBe("–");
  });
  it("picks units", () => {
    expect([null, 0.25, 219.6, 5130].map(formatMs)).toEqual(["–", "0.25 ms", "220 ms", "5.13 s"]);
    expect([300_000, 9_000_000].map(formatMs)).toEqual(["5 min", "2.5 h"]);
    expect([0, 1536, 15 * 2 ** 20, 2 ** 30].map(formatBytes)).toEqual(["0 B", "1.5 KB", "15 MB", "1.0 GB"]);
    expect(formatUSD(0.6716, 4)).toBe("$0.6716");
  });
  it("shows UTC", () => {
    expect(formatLogTime("2026-01-02T23:05:09.12Z")).toBe("Jan 2 23:05:09.120");
    const at = Date.parse("2026-01-02T23:59:45Z");
    expect(formatInterval(at, at + 15_000)).toBe("Jan 2 23:59:45–Jan 3 00:00:00");
    expect(formatInterval(at - 3_600_000, at)).toBe("Jan 2 22:59–23:59");
  });
});

describe("scale", () => {
  it("covers the maximum with a few round values", () => {
    for (const max of [0.3, 1, 7, 99, 2600, 123_456]) {
      const ticks = niceTicks(max);
      expect(ticks[0]).toBe(0);
      expect(ticks.at(-1)).toBeGreaterThanOrEqual(max);
      expect(ticks.length).toBeLessThanOrEqual(6);
    }
    expect(niceTicks(2600)).toEqual([0, 1000, 2000, 3000]);
    expect(niceTicks(0)).toEqual([0, 1]);
  });
  it("puts time labels at round times", () => {
    const from = Date.parse("2026-01-02T08:14:00Z");
    const { ticks } = timeTicks(from, from + 3_600_000, 6);
    expect(ticks.map((t) => new Date(t).toISOString().slice(11, 16))).toEqual(["08:20", "08:30", "08:40", "08:50", "09:00", "09:10"]);
  });
});

describe("route", () => {
  it("survives a round trip", () => {
    const hash = "#/logs?service=a%26b&level=ERROR&search=50%25+%23";
    const route = parseRoute(hash);
    expect(route).toMatchObject({ tab: "logs", range: "1h", service: "a&b", level: "ERROR", search: "50% #" });
    expect(parseRoute(formatRoute(route))).toEqual(route);
  });
  it("falls back to defaults", () => {
    expect(parseRoute("#/nope?range=3y&tab=logs&__proto__=x")).toEqual(parseRoute(""));
    expect(formatRoute(parseRoute(""))).toBe("#/overview");
  });
});

describe("api", () => {
  it("leaves out empty parameters", () => {
    expect(url("/v1/logs", { q: "a b", service: "", level: undefined, limit: 5 })).toBe("/v1/logs?q=a+b&limit=5");
    expect(url("/v1/logs")).toBe("/v1/logs");
  });
  it("reads lines that are split anywhere, even within a character", async () => {
    const bytes = new TextEncoder().encode('{"a":"é"}\n\n{"a":"2"}\n{"a":"last"}');
    const stream = new ReadableStream<Uint8Array>({
      start(controller) {
        for (const byte of bytes) controller.enqueue(new Uint8Array([byte]));
        controller.close();
      },
    });
    const got: { a: string }[] = [];
    for await (const value of readLines<{ a: string }>(stream)) got.push(value);
    expect(got.map((v) => v.a)).toEqual(["é", "2", "last"]);
  });
});

describe("withKeys", () => {
  it("keeps the keys of old rows when identical new ones arrive", () => {
    const row = { timestamp: "t", service_name: "s", span_id: null, message: "m" } as LogRow;
    const before = withKeys([row, row]).map((r) => r.key);
    const after = withKeys([row, row, row]).map((r) => r.key);
    expect(new Set(after).size).toBe(3);
    expect(after.slice(1)).toEqual(before);
  });
});
