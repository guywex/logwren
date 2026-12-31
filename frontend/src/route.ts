import { useSyncExternalStore } from "react";
import { LEVELS } from "./api";

export const TABS = ["overview", "logs", "assistant"] as const;
export type Tab = (typeof TABS)[number];

export const RANGES = [
  { value: "15m", label: "15 minutes" },
  { value: "1h", label: "hour" },
  { value: "6h", label: "6 hours" },
  { value: "24h", label: "24 hours" },
  { value: "168h", label: "7 days" },
] as const;

/** The tab and its filters. They live in the URL, so a view can be shared. */
export interface Route {
  tab: Tab;
  range: string;
  service: string;
  level: string;
  search: string;
  trace: string;
  /** Limits the logs to a fixed time window instead of the range. */
  from: string;
  to: string;
  question: string;
}

const DEFAULTS: Route = {
  tab: "overview",
  range: "1h",
  service: "",
  level: "",
  search: "",
  trace: "",
  from: "",
  to: "",
  question: "",
};

export function parseRoute(hash: string): Route {
  const [path = "", query = ""] = hash.replace(/^#\/?/, "").split("?", 2);
  const params = new URLSearchParams(query);
  const route = { ...DEFAULTS };
  for (const key of Object.keys(DEFAULTS) as (keyof Route)[]) {
    const value = params.get(key);
    if (key !== "tab" && value) route[key] = value;
  }
  route.tab = TABS.find((tab) => tab === path) ?? DEFAULTS.tab;
  if (!RANGES.some((r) => r.value === route.range)) route.range = DEFAULTS.range;
  if (!LEVELS.some((level) => level === route.level)) route.level = DEFAULTS.level;
  if (Number.isNaN(Date.parse(route.from)) || Number.isNaN(Date.parse(route.to))) {
    route.from = DEFAULTS.from;
    route.to = DEFAULTS.to;
  }
  return route;
}

export function formatRoute(route: Route): string {
  const params = new URLSearchParams();
  for (const [key, value] of Object.entries(route)) {
    if (key !== "tab" && value !== DEFAULTS[key as keyof Route]) params.set(key, value);
  }
  const query = params.toString();
  return `#/${route.tab}${query ? `?${query}` : ""}`;
}

function subscribe(onChange: () => void) {
  window.addEventListener("hashchange", onChange);
  return () => window.removeEventListener("hashchange", onChange);
}

export function useRoute(): Route {
  return parseRoute(useSyncExternalStore(subscribe, () => window.location.hash));
}

/** Changes parts of the route. Replacing it adds no step to the history. */
export function navigate(change: Partial<Route>, replace = false) {
  const hash = formatRoute({ ...parseRoute(window.location.hash), ...change });
  if (replace) window.location.replace(hash);
  else window.location.hash = hash;
}
