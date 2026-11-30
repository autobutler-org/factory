import { useContext, useRef, useState, type FormEvent } from "react";
import { ApiError, type WorkItem, type WorkItemDetail } from "./api";
import { label } from "./format";
import { navigate, useTitle } from "./nav";
import { ApiContext } from "./poll";

// The actions a person takes on work: create an item, and move one to a state the server allows.
// Each shows its pending state, then its result or the server's reason for refusing it. A 401
// hands back to the token prompt.

type Outcome =
  { kind: "idle" | "pending" } | { kind: "done" | "failed"; message: string; field?: string };

const IDLE: Outcome = { kind: "idle" };

function useApi() {
  const api = useContext(ApiContext);
  if (!api) throw new Error("actions need an ApiContext");
  return api;
}

// failure says why a request failed and what to do next. A request that never reached the server
// is a fetch TypeError; an answer carries the server's message.
function failure(err: unknown): string {
  if (err instanceof ApiError) return `${err.message.replace(/\.$/, "")}.`;
  return "Could not reach the server. Check the connection and try again; what you entered is kept.";
}

// Result is the action's live regions: success is a status and failure an alert. Both are on the
// page from the start, empty, so screen readers announce the text when it arrives (WCAG 4.1.3).
function Result({ outcome, id }: { outcome: Outcome; id: string }) {
  return (
    <>
      <p role="status">
        {outcome.kind === "done" ? outcome.message : outcome.kind === "pending" ? "Sending…" : ""}
      </p>
      <p role="alert" id={id} className="error">
        {outcome.kind === "failed" ? outcome.message : ""}
      </p>
    </>
  );
}

// moveName names a move as a person thinks of it. Which moves exist is the server's to say; this
// only words them. Back to ready drops the claim on an item being worked (a release), puts stopped
// work back in the queue (a re-queue) and reopens finished work.
export function moveName(from: string, to: string): string {
  if (to !== "ready") return label(to);
  if (from === "in_progress") return "ready (release it)";
  if (from === "failed" || from === "blocked") return "ready (re-queue it)";
  if (from === "completed" || from === "wont_fix") return "ready (reopen it)";
  return label(to);
}

// Move offers the moves the server allows from where the item is, each with a reason. After a
// move, or a refusal because the item changed meanwhile, it asks the page to load again, so the
// moves offered are the ones allowed now.
export function Move({ item, refresh }: { item: WorkItemDetail; refresh: () => void }) {
  const api = useApi();
  const [to, setTo] = useState("");
  const [reason, setReason] = useState("");
  const [outcome, setOutcome] = useState<Outcome>(IDLE);
  const reasonField = useRef<HTMLTextAreaElement>(null);
  const firstChoice = useRef<HTMLInputElement>(null);
  const allowed = item.allowed_transitions;
  // A poll can take a choice away; a choice that is no longer allowed is no choice.
  const chosen = allowed.includes(to) ? to : "";
  const pending = outcome.kind === "pending";

  const submit = async (e: FormEvent<HTMLFormElement>) => {
    e.preventDefault();
    if (pending) return;
    if (!chosen) {
      setOutcome({ kind: "failed", field: "to", message: "Choose the state to move it to." });
      firstChoice.current?.focus();
      return;
    }
    if (!reason.trim()) {
      setOutcome({
        kind: "failed",
        field: "reason",
        message: "Write a reason. It is kept in the item's timeline.",
      });
      reasonField.current?.focus();
      return;
    }
    setOutcome({ kind: "pending" });
    try {
      await api.post(`/work/${encodeURIComponent(item.id)}/transitions`, {
        to: chosen,
        reason: reason.trim(),
      });
      setTo("");
      setReason("");
      // A paused page does not load again until updates resume.
      setOutcome({
        kind: "done",
        message: `Moved to ${label(chosen)}.${api.paused ? " Resume updates to see it." : ""}`,
      });
      refresh();
    } catch (err) {
      if (err instanceof ApiError && err.status === 401) {
        api.refused();
        return;
      }
      const conflict = err instanceof ApiError && err.status === 409;
      setOutcome({
        kind: "failed",
        message: conflict
          ? `The server refused the move: ${failure(err)} The item may have changed; the moves below are the ones allowed now.`
          : failure(err),
      });
      if (conflict) refresh();
    }
  };

  const invalid = (field: string) =>
    outcome.kind === "failed" && outcome.field === field ? true : undefined;
  return (
    <section aria-labelledby="move">
      <h2 id="move">Move</h2>
      {allowed.length === 0 ? (
        <p>No move is allowed from {label(item.state)} right now.</p>
      ) : (
        <form className="action" onSubmit={submit} noValidate aria-labelledby="move">
          <fieldset role="radiogroup" aria-invalid={invalid("to")} aria-describedby="move-problem">
            <legend>Move to</legend>
            {allowed.map((s, i) => (
              <label key={s} className="choice">
                <input
                  ref={i === 0 ? firstChoice : undefined}
                  type="radio"
                  name="to"
                  value={s}
                  checked={chosen === s}
                  onChange={() => setTo(s)}
                />{" "}
                {moveName(item.state, s)}
              </label>
            ))}
          </fieldset>
          <label>
            Reason
            <textarea
              ref={reasonField}
              name="reason"
              rows={3}
              value={reason}
              onChange={(e) => setReason(e.target.value)}
              aria-invalid={invalid("reason")}
              aria-describedby="move-problem"
            />
          </label>
          <button type="submit" aria-disabled={pending || undefined}>
            {pending ? "Moving…" : "Move"}
          </button>
          <Result outcome={outcome} id="move-problem" />
        </form>
      )}
    </section>
  );
}

// NewWorkItem creates a work item. An Idempotency-Key, kept until the item exists, makes sending
// again after a failure that hid the answer (a dropped connection) return that item rather than
// create a second one.
export function NewWorkItem() {
  useTitle("New work item");
  const api = useApi();
  const [key] = useState(() => crypto.randomUUID());
  const [outcome, setOutcome] = useState<Outcome>(IDLE);
  const title = useRef<HTMLInputElement>(null);
  const priority = useRef<HTMLInputElement>(null);
  const pending = outcome.kind === "pending";

  const submit = async (e: FormEvent<HTMLFormElement>) => {
    e.preventDefault();
    if (pending) return;
    const form = new FormData(e.currentTarget);
    const text = (name: string) => String(form.get(name) ?? "").trim();
    if (!text("title")) {
      setOutcome({ kind: "failed", field: "title", message: "Enter a title." });
      title.current?.focus();
      return;
    }
    const prio = Number(text("priority") || "0");
    if (!Number.isInteger(prio)) {
      setOutcome({
        kind: "failed",
        field: "priority",
        message: "Enter the priority as a whole number, such as 0 or 5.",
      });
      priority.current?.focus();
      return;
    }
    setOutcome({ kind: "pending" });
    try {
      const res = await api.post<{ item: WorkItem }>(
        "/work",
        {
          title: text("title"),
          body: text("body"),
          repos: text("repos")
            .split(/[\s,]+/)
            .filter(Boolean),
          state: text("state"),
          priority: prio,
        },
        { "Idempotency-Key": key }
      );
      navigate(`/work/${encodeURIComponent(res.item.id)}`);
    } catch (err) {
      if (err instanceof ApiError && err.status === 401) {
        api.refused();
        return;
      }
      setOutcome({ kind: "failed", message: failure(err) });
    }
  };

  const invalid = (field: string) =>
    outcome.kind === "failed" && outcome.field === field ? true : undefined;
  return (
    <>
      <h1 tabIndex={-1}>New work item</h1>
      <form className="action" onSubmit={submit} noValidate aria-label="New work item">
        <label>
          Title
          <input
            ref={title}
            name="title"
            maxLength={1024}
            required
            aria-invalid={invalid("title")}
            aria-describedby="new-problem"
          />
        </label>
        <label>
          Body
          <textarea name="body" rows={6} />
        </label>
        <label>
          Repositories
          <input
            name="repos"
            placeholder="owner/name"
            spellCheck={false}
            aria-describedby="repos-help"
          />
        </label>
        <p id="repos-help" className="meta">
          Separate several with commas.
        </p>
        <fieldset>
          <legend>Start in</legend>
          <label className="choice">
            <input type="radio" name="state" value="ready" defaultChecked /> ready, to be worked
          </label>
          <label className="choice">
            <input type="radio" name="state" value="design" /> design, still being specified
          </label>
        </fieldset>
        <label>
          Priority
          <input
            ref={priority}
            name="priority"
            type="number"
            step={1}
            defaultValue={0}
            inputMode="numeric"
            aria-invalid={invalid("priority")}
            aria-describedby="priority-help new-problem"
          />
        </label>
        <p id="priority-help" className="meta">
          Higher is taken first.
        </p>
        <button type="submit" aria-disabled={pending || undefined}>
          {pending ? "Creating…" : "Create"}
        </button>
        <Result outcome={outcome} id="new-problem" />
      </form>
    </>
  );
}
