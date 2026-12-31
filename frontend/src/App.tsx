import { Activity, LogOut, Moon, ScrollText, Sparkles, Sun, TriangleAlert, type LucideIcon } from "lucide-react";
import { useEffect, useState } from "react";
import { usePoll, useSession } from "./api";
import { AssistantTab } from "./AssistantTab";
import { ErrorBoundary } from "./ErrorBoundary";
import { Login } from "./Login";
import { LogsTab } from "./LogsTab";
import { OverviewTab } from "./OverviewTab";
import { formatRoute, TABS, useRoute, type Tab } from "./route";

const TAB_INFO: Record<Tab, { label: string; icon: LucideIcon }> = {
  overview: { label: "Overview", icon: Activity },
  logs: { label: "Logs", icon: ScrollText },
  assistant: { label: "Assistant", icon: Sparkles },
};

export function App() {
  const { loggedIn, user, error, login, logout } = useSession();
  if (loggedIn) return <Dashboard user={user} onLogout={logout} />;
  if (loggedIn === false) return <Login onLogin={login} />;
  // Say nothing while loading: it takes a moment, and text would only flash.
  if (!error) return null;
  return (
    <main className="mx-auto max-w-sm px-4 pt-24">
      <ErrorNote>Cannot load the dashboard: {error}. Trying again.</ErrorNote>
    </main>
  );
}

function Dashboard({ user, onLogout }: { user: string; onLogout: () => Promise<void> }) {
  const [logoutError, setLogoutError] = useState("");
  const route = useRoute();
  const services = usePoll<{ services: string[] }>("/v1/services", 15_000);
  const names = services.data?.services ?? [];
  const label = TAB_INFO[route.tab].label;

  useEffect(() => {
    document.title = `${label} – logwren`;
  }, [label]);

  return (
    <div className="mx-auto flex min-h-screen max-w-7xl flex-col gap-4 px-4 pb-8 sm:px-6">
      <header className="flex flex-wrap items-center gap-x-6 gap-y-1 border-b border-line pt-3">
        <span className="flex items-center gap-2 pb-2 text-base font-semibold">
          <img src="/icon.svg" alt="" className="size-5" />
          logwren
        </span>
        <nav className="flex gap-1" aria-label="Main">
          {TABS.map((tab) => {
            const { label, icon: Icon } = TAB_INFO[tab];
            const active = tab === route.tab;
            return (
              <a
                key={tab}
                // The range and service carry over, the other filters do not.
                href={formatRoute({ ...route, tab, level: "", search: "", trace: "", from: "", to: "", question: "" })}
                aria-current={active ? "page" : undefined}
                className={`-mb-px flex items-center gap-1.5 border-b-2 px-3 pt-1 pb-3 ${
                  active ? "border-accent font-medium text-ink" : "border-transparent text-muted hover:text-ink"
                }`}
              >
                <Icon className="size-4" aria-hidden />
                {label}
              </a>
            );
          })}
        </nav>
        <span className="ml-auto flex items-center gap-3 pb-2 text-muted">
          <span className="hidden sm:inline">All times are UTC</span>
          <ThemeButton />
          <button
            type="button"
            className="rounded-md p-1.5 hover:bg-hover hover:text-ink"
            aria-label={`Log out ${user}`}
            title={`Log out ${user}`}
            onClick={() => void onLogout().catch(() => setLogoutError("Could not log out, because the server cannot be reached."))}
          >
            <LogOut className="size-4" aria-hidden />
          </button>
        </span>
      </header>

      {logoutError && <ErrorNote>{logoutError}</ErrorNote>}
      {services.error && <ErrorNote>Cannot load services: {services.error}. Trying again.</ErrorNote>}

      <main className="flex flex-col gap-4">
        <ErrorBoundary
          resetKey={formatRoute(route)}
          fallback={<ErrorNote>This view cannot be shown. Change the filters or reload the page.</ErrorNote>}
        >
          {route.tab === "overview" && <OverviewTab route={route} services={names} />}
          {route.tab === "logs" && <LogsTab route={route} services={names} />}
        </ErrorBoundary>
        {/* Stays mounted, so that switching tabs does not stop an investigation. */}
        <div hidden={route.tab !== "assistant"}>
          <AssistantTab question={route.question} />
        </div>
      </main>
    </div>
  );
}

export function ErrorNote({ children }: { children: React.ReactNode }) {
  return (
    <p role="alert" className="card flex items-center gap-2 px-3 py-2">
      <TriangleAlert className="size-4 shrink-0 text-critical" aria-hidden />
      <span className="min-w-0 break-words">{children}</span>
    </p>
  );
}

const THEME_KEY = "logwren-theme";
type Theme = "light" | "dark";

/** Returns nothing if there is no choice, or if the browser blocks storage. */
function savedTheme(): Theme | undefined {
  try {
    const saved = localStorage.getItem(THEME_KEY);
    return saved === "light" || saved === "dark" ? saved : undefined;
  } catch {
    return undefined;
  }
}

function saveTheme(theme: Theme) {
  try {
    localStorage.setItem(THEME_KEY, theme);
  } catch {
    // The choice lasts until the page is reloaded.
  }
}

function ThemeButton() {
  // Follows the system until the user chooses.
  const [chosen, setChosen] = useState(savedTheme);
  useEffect(() => {
    if (chosen) document.documentElement.dataset.theme = chosen;
  }, [chosen]);
  const theme = chosen ?? (matchMedia("(prefers-color-scheme: dark)").matches ? "dark" : "light");
  const next = theme === "dark" ? "light" : "dark";
  const Icon = theme === "dark" ? Sun : Moon;
  return (
    <button
      type="button"
      className="rounded-md p-1.5 hover:bg-hover hover:text-ink"
      aria-label={`Use the ${next} theme`}
      onClick={() => {
        saveTheme(next);
        setChosen(next);
      }}
    >
      <Icon className="size-4" aria-hidden />
    </button>
  );
}
