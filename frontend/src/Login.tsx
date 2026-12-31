import { useEffect, useState } from "react";
import { ErrorNote } from "./App";

export function Login({ onLogin }: { onLogin: (password: string) => Promise<void> }) {
  const [password, setPassword] = useState("");
  const [error, setError] = useState("");
  const [busy, setBusy] = useState(false);

  useEffect(() => {
    document.title = "Log in – logwren";
  }, []);

  async function submit() {
    setBusy(true);
    setError("");
    try {
      await onLogin(password); // this page goes away if it works
    } catch (err) {
      setError(err instanceof TypeError ? "the server cannot be reached" : (err as Error).message);
      setBusy(false);
    }
  }

  return (
    <main className="mx-auto flex max-w-sm flex-col gap-4 px-4 pt-24">
      <h1 className="flex items-center gap-2 text-base font-semibold">
        <img src="/icon.svg" alt="" className="size-5" />
        logwren
      </h1>
      <form
        className="card flex flex-col gap-3 p-4"
        onSubmit={(e) => {
          e.preventDefault();
          void submit();
        }}
      >
        {/* Password managers want a user name to file the password under. */}
        <input type="text" name="username" autoComplete="username" value="logwren" readOnly hidden />
        <label className="flex flex-col gap-1">
          Password
          <input
            type="password"
            name="password"
            autoComplete="current-password"
            required
            className="control h-10"
            value={password}
            onChange={(e) => setPassword(e.target.value)}
          />
        </label>
        <button
          type="submit"
          disabled={busy || !password}
          className="h-10 rounded-md bg-accent-strong px-4 font-medium text-white hover:opacity-90 disabled:opacity-50"
        >
          Log in
        </button>
        {error && <ErrorNote>Not logged in: {error}.</ErrorNote>}
      </form>
      <div className="text-muted">
        <p>To see the admin password, run this on the server:</p>
        <pre className="mt-1 font-mono text-[13px] whitespace-pre-wrap">docker compose exec logwren /logwren credentials</pre>
      </div>
    </main>
  );
}
