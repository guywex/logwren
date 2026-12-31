import { useEffect, useRef, useState } from "react";

export const LEVELS = ["ERROR", "WARN", "INFO", "DEBUG"] as const;
export type Level = (typeof LEVELS)[number];

export interface Health {
  requests: number;
  errors: number;
  p95_ms: number | null;
}

export interface Bucket extends Health {
  start: string;
}

export interface Overview {
  from: string;
  to: string;
  step_seconds: number;
  total: Health;
  buckets: Bucket[];
  services: (Health & { service_name: string })[];
}

export interface PriceItem {
  label: string;
  quantity: number;
  unit: string;
  rate: number;
  cost: number;
}

export interface Savings {
  since: string | null;
  total_usd: number;
  items: PriceItem[];
  monthly_usd: number;
  monthly_items: PriceItem[];
  price_source: string;
  prices_as_of: string;
}

export interface Stats {
  since_start: { sampled_out: number; dropped_storage_cap: number; dropped_write_error: number };
  storage: { disk_bytes: number; max_bytes: number; evicted_bytes: number };
}

export interface LogRow {
  timestamp: string;
  service_name: string;
  level: Level;
  message: string;
  trace_id: string | null;
  span_id: string | null;
  duration_ms: number | null;
  metadata: Record<string, unknown> | null;
}

export interface Logs {
  logs: LogRow[];
  has_more: boolean;
}

export interface AssistantStatus {
  enabled: boolean;
  provider?: string;
  model?: string;
}

export interface Query {
  id: number;
  purpose: string;
  sql: string;
  done: boolean;
  elapsed_ms: number;
  error?: string;
  result?: { columns: string[]; rows: (string | null)[][]; truncated: boolean };
}

export interface AskMessage {
  query?: Query;
  answer?: string;
  /** Details in the answer that no query returned. */
  unsupported?: string[];
  error?: string;
}

/** Builds a URL and leaves out empty parameters. */
export function url(path: string, params: Record<string, string | number | undefined> = {}): string {
  const query = new URLSearchParams();
  for (const [key, value] of Object.entries(params)) {
    if (value !== undefined && value !== "") query.set(key, String(value));
  }
  const text = query.toString();
  return text ? `${path}?${text}` : path;
}

const LOGGED_OUT = "logwren:logged-out";

async function errorFrom(res: Response): Promise<Error> {
  // The session ended. Every request notices, so tell the page only from here.
  if (res.status === 401) window.dispatchEvent(new Event(LOGGED_OUT));
  const body: unknown = await res.json().catch(() => null);
  if (body && typeof body === "object" && "error" in body && typeof body.error === "string") {
    return new Error(body.error);
  }
  return new Error(`the server replied with status ${res.status}`);
}

async function getJSON<T>(address: string, signal: AbortSignal): Promise<T> {
  const res = await fetch(address, { signal });
  if (!res.ok) throw await errorFrom(res);
  return (await res.json()) as T;
}

async function postJSON<T>(address: string, body: unknown): Promise<T> {
  const res = await fetch(address, {
    method: "POST",
    headers: { "Content-Type": "application/json" },
    body: JSON.stringify(body),
  });
  if (!res.ok) throw await errorFrom(res);
  return (await res.json()) as T;
}

/** Whether this browser is logged in, or undefined until the server says so. */
export function useSession() {
  const { data, error } = usePoll<{ logged_in: boolean; user?: string }>("/v1/session", 0);
  const [changed, setChanged] = useState<{ logged_in: boolean; user?: string }>();

  useEffect(() => {
    const onLoggedOut = () => setChanged({ logged_in: false });
    window.addEventListener(LOGGED_OUT, onLoggedOut);
    return () => window.removeEventListener(LOGGED_OUT, onLoggedOut);
  }, []);

  return {
    loggedIn: (changed ?? data)?.logged_in,
    user: (changed ?? data)?.user ?? "",
    error,
    async login(password: string) {
      setChanged(await postJSON("/v1/login", { password }));
    },
    async logout() {
      setChanged(await postJSON("/v1/logout", {}));
    },
  };
}

export interface Polled<T> {
  data: T | undefined;
  error: string | undefined;
  /** The data belongs to an earlier address. */
  stale: boolean;
}

/** Longer than the server works on any request. */
const TIMEOUT_MS = 40_000;
const RETRY_MS = 10_000;

/**
 * Loads an address now and then every intervalMs, or only until it succeeds if
 * that is 0. It keeps the previous data while it loads another address, and does
 * nothing while the page is hidden.
 */
export function usePoll<T>(address: string, intervalMs: number): Polled<T> {
  const [state, setState] = useState<{ address: string; data?: T; error?: string }>({ address });

  useEffect(() => {
    const abort = new AbortController();
    let timer: ReturnType<typeof setTimeout> | undefined;
    let loading = false;
    let nextMs = intervalMs;

    async function load() {
      loading = true;
      nextMs = intervalMs;
      clearTimeout(timer);
      try {
        const data = await getJSON<T>(address, AbortSignal.any([abort.signal, AbortSignal.timeout(TIMEOUT_MS)]));
        if (!abort.signal.aborted) setState({ address, data });
      } catch (err) {
        if (abort.signal.aborted) return;
        let error = (err as Error).message;
        if (err instanceof TypeError) error = "the server cannot be reached";
        if ((err as Error).name === "TimeoutError") error = "the server does not answer";
        // Do not pass off the data of another address as the data of this one.
        setState((old) => ({ address, data: old.address === address ? old.data : undefined, error }));
        nextMs = intervalMs || RETRY_MS;
      }
      loading = false;
      if (nextMs > 0 && !document.hidden && !abort.signal.aborted) {
        timer = setTimeout(() => void load(), nextMs);
      }
    }

    function onVisibilityChange() {
      clearTimeout(timer);
      if (!document.hidden && !loading && nextMs > 0) void load();
    }

    void load();
    document.addEventListener("visibilitychange", onVisibilityChange);
    return () => {
      abort.abort();
      clearTimeout(timer);
      document.removeEventListener("visibilitychange", onVisibilityChange);
    };
  }, [address, intervalMs]);

  return { data: state.data, error: state.error, stale: state.address !== address };
}

/** Splits a stream of bytes into the JSON values on its lines. */
export async function* readLines<T>(stream: ReadableStream<Uint8Array>): AsyncGenerator<T> {
  const reader = stream.getReader();
  const decoder = new TextDecoder();
  let rest = "";
  try {
    for (;;) {
      const { done, value } = await reader.read();
      rest += done ? decoder.decode() : decoder.decode(value, { stream: true });
      const lines = rest.split("\n");
      rest = done ? "" : (lines.pop() ?? "");
      for (const line of lines) {
        if (line.trim()) yield JSON.parse(line) as T;
      }
      if (done) return;
    }
  } finally {
    await reader.cancel().catch(() => undefined);
  }
}

async function* ask(question: string, signal: AbortSignal): AsyncGenerator<AskMessage> {
  const res = await fetch("/v1/ask", {
    method: "POST",
    headers: { "Content-Type": "application/json" },
    body: JSON.stringify({ question }),
    signal,
  });
  if (!res.ok || !res.body) throw await errorFrom(res);
  yield* readLines<AskMessage>(res.body);
}

export interface Investigation {
  question: string;
  queries: Query[];
  running: boolean;
  answer?: string;
  unsupported?: string[];
  error?: string;
}

/** Holds the latest question to the assistant and its progress. */
export function useInvestigation() {
  const [current, setCurrent] = useState<Investigation>();
  const abort = useRef<AbortController>(undefined);

  useEffect(() => () => abort.current?.abort(), []);

  async function start(question: string) {
    abort.current?.abort();
    const controller = new AbortController();
    abort.current = controller;
    let state: Investigation = { question, queries: [], running: true };
    const update = (change: Partial<Investigation>) => {
      if (abort.current !== controller) return; // a newer question replaced this one
      state = { ...state, ...change };
      setCurrent(state);
    };
    update({});
    try {
      for await (const { query, answer, unsupported, error } of ask(question, controller.signal)) {
        if (query) update({ queries: [...state.queries.filter((q) => q.id !== query.id), query] });
        if (answer) update({ answer, unsupported });
        if (error) update({ error });
      }
      if (!state.answer && !state.error) update({ error: "the connection ended before there was an answer" });
    } catch (err) {
      if (controller.signal.aborted) update({ error: "stopped" });
      else update({ error: err instanceof TypeError ? "the connection to the server was lost" : (err as Error).message });
    }
    update({ running: false });
  }

  return { current, start, stop: () => abort.current?.abort() };
}
