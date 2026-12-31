import { cleanup, render, screen, waitFor } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { afterEach, beforeEach, expect, it, vi } from "vitest";
import { App } from "./App";

const requests: string[] = [];
let answers: Record<string, () => Response>;

const json = (body: unknown, status = 200) => new Response(JSON.stringify(body), { status });

beforeEach(() => {
  requests.length = 0;
  answers = {
    "/v1/session": () => json({ logged_in: true, user: "ana" }),
    "/v1/services": () => json({ services: ["api", "orders"] }),
    "/v1/assistant": () => json({ enabled: false }),
    "/v1/logs": () =>
      json({
        logs: [
          {
            timestamp: "2026-01-02T03:04:05.006Z",
            service_name: "orders",
            level: "ERROR",
            message: "<b>boom</b>",
            trace_id: "abc",
            span_id: null,
            duration_ms: 12,
            metadata: { "http.status_code": 504 },
          },
        ],
        has_more: false,
      }),
  };
  vi.stubGlobal("matchMedia", () => ({ matches: false }));
  vi.stubGlobal("fetch", (address: string) => {
    requests.push(address);
    const answer = answers[address.split("?")[0] ?? ""];
    return answer ? Promise.resolve(answer()) : Promise.reject(new TypeError("no server"));
  });
});

afterEach(() => {
  cleanup();
  vi.unstubAllGlobals();
});

const lastLogsRequest = () => requests.findLast((r) => r.startsWith("/v1/logs"));

it("expands a log and pauses the live view", async () => {
  window.location.hash = "#/logs";
  render(<App />);
  const row = await screen.findByRole("button", { name: /<b>boom<\/b>/ });
  expect(screen.getByRole("button", { name: "Pause" })).toBeTruthy();
  await userEvent.click(row);
  expect(screen.getByText(/"http.status_code": 504/)).toBeTruthy();
  expect(screen.getByRole("button", { name: "Go live" })).toBeTruthy();
});

it("sends the filters to the server", async () => {
  window.location.hash = "#/logs";
  render(<App />);
  await screen.findByRole("option", { name: "orders" });
  await userEvent.selectOptions(screen.getByLabelText("Service"), "orders");
  await userEvent.selectOptions(screen.getByLabelText("Level"), "ERROR");
  await userEvent.type(screen.getByLabelText("Search messages and metadata"), "50% off");
  await waitFor(() => expect(lastLogsRequest()).toBe("/v1/logs?range=1h&service=orders&level=ERROR&q=50%25+off&limit=100"));
});

it("keeps the focus in the search box, and follows links", async () => {
  window.location.hash = "#/logs";
  render(<App />);
  const box = await screen.findByLabelText<HTMLInputElement>("Search messages and metadata");
  await userEvent.type(box, "ab");
  await waitFor(() => expect(lastLogsRequest()).toContain("q=ab"));
  await userEvent.keyboard("cd"); // goes to what has the focus
  await waitFor(() => expect(lastLogsRequest()).toContain("q=abcd"));
  window.location.hash = "#/logs?search=linked";
  await waitFor(() => expect(box.value).toBe("linked"));
});

it("does not show old data under a new filter that fails", async () => {
  window.location.hash = "#/logs";
  render(<App />);
  await screen.findByRole("button", { name: /boom/ });
  answers["/v1/logs"] = () => json({ error: "overloaded" }, 503);
  await userEvent.selectOptions(screen.getByLabelText("Level"), "WARN");
  expect(await screen.findByText(/overloaded/)).toBeTruthy();
  expect(screen.queryByRole("button", { name: /boom/ })).toBeNull();
});

it("works with a broken link and without storage", async () => {
  vi.stubGlobal("localStorage", {
    getItem: () => {
      throw new Error("blocked");
    },
  });
  window.location.hash = "#/logs?from=x&to=y&level=nope";
  render(<App />);
  await screen.findByRole("button", { name: /boom/ });
  expect(lastLogsRequest()).toBe("/v1/logs?range=1h&limit=100");
});

it("explains how to set up the assistant", async () => {
  window.location.hash = "#/assistant";
  render(<App />);
  expect(await screen.findByText(/ANTHROPIC_API_KEY/)).toBeTruthy();
  expect(screen.getByLabelText<HTMLInputElement>("Question").disabled).toBe(true);
});

it("shows the queries and an answer without links or images", async () => {
  answers["/v1/assistant"] = () => json({ enabled: true, provider: "Fake", model: "fake-1" });
  const query = { id: 1, purpose: "Count errors", sql: "SELECT 1" };
  const lines = [
    { query: { ...query, done: false, elapsed_ms: 0 } },
    { query: { ...query, done: true, elapsed_ms: 5, result: { columns: ["n"], rows: [["42"], [null]], truncated: false } } },
    { answer: "**It was DNS.** [click](https://evil.example) ![x](https://evil.example/x.png) <script>1</script>", unsupported: ["78%", "7a2c"] },
  ];
  answers["/v1/ask"] = () => new Response(lines.map((l) => JSON.stringify(l)).join("\n"));
  window.location.hash = "#/assistant?question=What%20failed%3F";
  const { container } = render(<App />);
  await waitFor(() => expect(screen.getByLabelText<HTMLInputElement>("Question").disabled).toBe(false));
  await userEvent.click(screen.getByRole("button", { name: "Ask" }));

  expect((await screen.findByText("It was DNS.")).tagName).toBe("STRONG");
  expect(screen.getAllByText("Count errors")).toHaveLength(1);
  expect(screen.getByText("2 rows, 5 ms")).toBeTruthy();
  expect(screen.getByText("NULL")).toBeTruthy();
  expect(screen.getByText("78%, 7a2c")).toBeTruthy();
  const investigation = container.querySelector('[aria-label="Investigation"]');
  expect(investigation?.querySelectorAll("a, img, script")).toHaveLength(0);
});

it("reports errors", async () => {
  answers["/v1/logs"] = () => json({ error: "the query took too long" }, 503);
  delete answers["/v1/services"];
  window.location.hash = "#/logs";
  render(<App />);
  expect(await screen.findByText(/the query took too long/)).toBeTruthy();
  expect(await screen.findByText(/the server cannot be reached/)).toBeTruthy();
});

it("asks for the password first, and again when the session ends", async () => {
  answers["/v1/session"] = () => json({ logged_in: false });
  answers["/v1/login"] = () => json({ error: "wrong password" }, 401);
  window.location.hash = "#/logs";
  render(<App />);
  const field = await screen.findByLabelText("Password");
  expect(requests).toEqual(["/v1/session"]); // nothing else before the login
  await userEvent.type(field, "nope{Enter}");
  expect(await screen.findByText(/wrong password/)).toBeTruthy();

  answers["/v1/login"] = () => json({ logged_in: true });
  await userEvent.click(screen.getByRole("button", { name: "Log in" }));
  expect(await screen.findByRole("button", { name: /boom/ })).toBeTruthy();

  answers["/v1/logs"] = () => json({ error: "log in" }, 401);
  await userEvent.selectOptions(screen.getByLabelText("Level"), "ERROR");
  expect(await screen.findByLabelText("Password")).toBeTruthy();
  expect(screen.queryByRole("button", { name: /boom/ })).toBeNull();
});

it("logs out", async () => {
  answers["/v1/logout"] = () => json({ logged_in: false });
  render(<App />);
  await userEvent.click(await screen.findByRole("button", { name: "Log out ana" }));
  expect(await screen.findByLabelText("Password")).toBeTruthy();
});
