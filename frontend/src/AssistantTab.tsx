import { Check, CircleX, LoaderCircle, Search, Square, TriangleAlert } from "lucide-react";
import { useState } from "react";
import Markdown from "react-markdown";
import { useInvestigation, usePoll, type AssistantStatus, type Query } from "./api";
import { ErrorNote } from "./App";
import { ErrorBoundary } from "./ErrorBoundary";

const EXAMPLES = [
  "Why did errors spike in the last 15 minutes?",
  "Which service got slower in the last hour, and why?",
  "What changed just before the last incident?",
];

/** The most that the server accepts, in bytes. */
const MAX_QUESTION = 2000;

export function AssistantTab({ question }: { question: string }) {
  const { data: status, error } = usePoll<AssistantStatus>("/v1/assistant", 0);
  const { current, start, stop } = useInvestigation();
  const running = current?.running ?? false;

  return (
    <div className="mx-auto flex max-w-4xl flex-col gap-4">
      {error && <ErrorNote>Cannot reach the assistant: {error}.</ErrorNote>}
      {status && !status.enabled && <SetupNote />}
      {/* The key puts a linked question into the field. */}
      <QuestionForm
        key={question}
        initial={question}
        disabled={!status?.enabled}
        running={running}
        onAsk={(q) => void start(q)}
        onStop={stop}
      />
      {status?.enabled && (
        <p className="text-muted">
          Your question, the names of your services, and the rows shown under each step are sent to {status.provider} ({status.model}).
        </p>
      )}
      {current && (
        <section aria-label="Investigation" className="card flex flex-col gap-4 p-4">
          <h2 className="text-base font-semibold break-words">{current.question}</h2>
          {current.answer && <Answer text={current.answer} />}
          {current.unsupported && <Unsupported details={current.unsupported} />}
          {current.error && <ErrorNote>No answer: {current.error}.</ErrorNote>}
          {running && !current.answer && (
            <output className="flex items-center gap-2 text-muted">
              <LoaderCircle className="size-4 animate-spin" aria-hidden />
              {current.queries.some((q) => !q.done) ? "Running a query" : "Thinking"}
            </output>
          )}
          {current.queries.length > 0 && (
            <div>
              <h3 className="font-medium">Queries behind this answer</h3>
              <p className="mb-1 text-muted">Models can get details wrong. Check the answer against these results before you act on it.</p>
              <ol className="flex flex-col">
                {current.queries.map((q) => (
                  <Step key={q.id} query={q} />
                ))}
              </ol>
            </div>
          )}
        </section>
      )}
    </div>
  );
}

interface FormProps {
  initial: string;
  disabled: boolean;
  running: boolean;
  onAsk: (question: string) => void;
  onStop: () => void;
}

function QuestionForm({ initial, disabled, running, onAsk, onStop }: FormProps) {
  const [text, setText] = useState(initial);
  const submit = (question: string) => {
    if (question.trim()) onAsk(question.trim());
  };
  return (
    <form
      className="flex flex-col gap-3"
      onSubmit={(e) => {
        e.preventDefault();
        if (!running) submit(text);
      }}
    >
      <div className="flex gap-2">
        <label className="relative flex-1">
          <Search className="absolute top-3 left-3 size-4 text-muted" aria-hidden />
          <input
            className="control h-10 w-full pl-9 disabled:opacity-50"
            placeholder="Ask about your logs and traces"
            aria-label="Question"
            maxLength={MAX_QUESTION / 4}
            value={text}
            disabled={disabled}
            onChange={(e) => setText(e.target.value)}
          />
        </label>
        {running ? (
          <button type="button" className="button h-10" onClick={onStop}>
            <Square className="size-4" aria-hidden />
            Stop
          </button>
        ) : (
          <button
            type="submit"
            disabled={disabled || !text.trim()}
            className="h-10 rounded-md bg-accent-strong px-4 font-medium text-white hover:opacity-90 disabled:opacity-50"
          >
            Ask
          </button>
        )}
      </div>
      <div className="flex flex-wrap gap-2">
        {EXAMPLES.map((example) => (
          <button
            key={example}
            type="button"
            className="button h-auto min-h-8 py-1 text-left"
            disabled={disabled || running}
            onClick={() => {
              setText(example);
              submit(example);
            }}
          >
            {example}
          </button>
        ))}
      </div>
    </form>
  );
}

function SetupNote() {
  return (
    <div className="card flex flex-col gap-2 p-4">
      <h2 className="font-medium">The assistant needs a language model</h2>
      <p>
        Copy <code>.env.example</code> to <code>.env</code>, set one of these keys, and run{" "}
        <code>docker compose up -d</code>:
      </p>
      <pre className="overflow-x-auto rounded-md bg-page p-3 font-mono text-[13px]">
        {"ANTHROPIC_API_KEY=...\n# or\nOPENAI_API_KEY=..."}
      </pre>
      <p className="text-muted">Everything else works without it, and nothing leaves this server until you ask a question.</p>
    </div>
  );
}

/**
 * Whether the Markdown parser can handle a text. Nesting makes it slow, and
 * thousands of levels crash the browser. Real answers are far below this, but
 * text in the logs may talk a model into something else.
 */
export function isSimpleMarkdown(text: string): boolean {
  return (
    text.length <= 8000 &&
    !/^(?:[ \t]*(?:[>*+-]|\d{1,9}[.)])){12}/m.test(text) &&
    (text.match(/[*_[\]]/g)?.length ?? 0) <= 500
  );
}

function Answer({ text }: { text: string }) {
  const plain = <p className="min-w-0 leading-relaxed break-words whitespace-pre-wrap">{text}</p>;
  if (!isSimpleMarkdown(text)) return plain;
  return (
    <ErrorBoundary resetKey={text} fallback={plain}>
      <Formatted text={text} />
    </ErrorBoundary>
  );
}

function Formatted({ text }: { text: string }) {
  return (
    <div className="flex min-w-0 flex-col gap-2 leading-relaxed break-words [&_pre]:overflow-x-auto [&_code]:font-mono [&_code]:text-[13px] [&_code]:break-words [&_li]:ml-5 [&_ol]:list-decimal [&_ul]:list-disc">
      {/* Text from logs can end up in the answer. Without links and images, it
          cannot send the reader or any data elsewhere. */}
      <Markdown
        allowedElements={["p", "strong", "em", "code", "pre", "ul", "ol", "li", "br", "blockquote", "h1", "h2", "h3"]}
        unwrapDisallowed
      >
        {text}
      </Markdown>
    </div>
  );
}

function Unsupported({ details }: { details: string[] }) {
  return (
    <div className="card flex items-start gap-2 px-3 py-2">
      <TriangleAlert className="mt-0.5 size-4 shrink-0 text-warning" aria-hidden />
      <p className="min-w-0 break-words">
        Not in the query results: <strong>{details.join(", ")}</strong>. The model calculated or made up these details.
      </p>
    </div>
  );
}

function Step({ query }: { query: Query }) {
  const rows = query.result?.rows.length ?? 0;
  return (
    <li className="border-b border-line last:border-b-0">
      <details>
        <summary className="flex items-center gap-2 py-2">
          {!query.done && <LoaderCircle className="size-4 shrink-0 animate-spin text-muted" aria-hidden />}
          {query.done && query.error && <CircleX className="size-4 shrink-0 text-critical" aria-hidden />}
          {query.done && !query.error && <Check className="size-4 shrink-0 text-good" aria-hidden />}
          <span className="min-w-0 break-words underline decoration-axis underline-offset-2">
            {query.purpose || `Query ${query.id}`}
          </span>
          <span className="ml-auto shrink-0 text-muted tabular-nums">
            {query.done && (query.error ? "failed" : `${rows}${query.result?.truncated ? "+ rows" : rows === 1 ? " row" : " rows"}, ${query.elapsed_ms} ms`)}
          </span>
        </summary>
        <div className="flex flex-col gap-2 pb-3">
          <pre className="rounded-md bg-page p-3 font-mono text-[13px] break-words whitespace-pre-wrap">{query.sql}</pre>
          {query.error && <p className="font-mono text-[13px] break-words whitespace-pre-wrap">{query.error}</p>}
          {query.result && <ResultTable result={query.result} />}
        </div>
      </details>
    </li>
  );
}

function ResultTable({ result }: { result: NonNullable<Query["result"]> }) {
  if (result.rows.length === 0) return <p className="text-muted">No rows</p>;
  return (
    <div className="card max-h-80 overflow-auto">
      <table className="table-plain font-mono text-[13px]">
        <thead className="sticky top-0 bg-surface">
          <tr>
            {result.columns.map((name, i) => (
              <th key={i}>{name}</th>
            ))}
          </tr>
        </thead>
        <tbody>
          {result.rows.map((row, i) => (
            <tr key={i}>
              {row.map((cell, j) => (
                <td key={j} className="max-w-md break-words">
                  {cell ?? <span className="text-muted">NULL</span>}
                </td>
              ))}
            </tr>
          ))}
        </tbody>
      </table>
      {result.truncated && <p className="p-3 text-muted">More rows matched. The model saw only these.</p>}
    </div>
  );
}
