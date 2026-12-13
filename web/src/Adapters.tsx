import { Fragment, useContext, useRef, useState, type FormEvent } from "react";
import { flushSync } from "react-dom";
import { ApiError, type DeliveriesResponse, type Delivery, type ReplayResult } from "./api";
import { Block, label, State, Status, Time } from "./format";
import { useTitle } from "./nav";
import { ApiContext, usePoll } from "./poll";

const RESULTS = [
  { value: "applied", text: "Applied" },
  { value: "ignored", text: "Ignored" },
  { value: "rejected", text: "Rejected" },
  { value: "error", text: "Error" },
  { value: "processing", text: "Processing" },
] as const;

type Feedback = { kind: "idle" } | { kind: "pending" | "done" | "failed"; message: string };

const IDLE: Feedback = { kind: "idle" };

function deliveryKey(d: Pick<Delivery, "source" | "delivery_id">): string {
  return `${d.source}\n${d.delivery_id}`;
}

export function Adapters() {
  useTitle("Adapters");
  const api = useContext(ApiContext);
  if (!api) throw new Error("Adapters needs an ApiContext");

  const [filter, setFilter] = useState({ source: "", result: "" });
  const [pending, setPending] = useState<string | null>(null);
  const pendingRef = useRef<string | null>(null);
  const [feedback, setFeedback] = useState<Feedback>(IDLE);
  const sourceField = useRef<HTMLSelectElement>(null);

  const params = new URLSearchParams();
  if (filter.source) params.set("source", filter.source);
  if (filter.result) params.set("result", filter.result);
  const query = params.toString();
  const path = query ? `/adapters/deliveries?${query}` : "/adapters/deliveries";

  const poll = usePoll(path, (get, signal) => get<DeliveriesResponse>(path, signal));
  const { data } = poll;

  const sources = Array.from(
    new Set([...(data?.adapters ?? []), ...(filter.source ? [filter.source] : [])])
  );

  const apply = (e: FormEvent<HTMLFormElement>) => {
    e.preventDefault();
    const form = new FormData(e.currentTarget);
    setFilter({
      source: String(form.get("source") ?? "").trim(),
      result: String(form.get("result") ?? "").trim(),
    });
  };

  // Clear filters removes itself, so focus moves to the first filter control.
  const clear = () => {
    flushSync(() => setFilter({ source: "", result: "" }));
    sourceField.current?.focus();
  };

  const replay = async (d: Delivery) => {
    const key = deliveryKey(d);
    if (pendingRef.current === key) return;
    pendingRef.current = key;
    setPending(key);
    setFeedback({ kind: "pending", message: `Replaying ${d.delivery_id}…` });
    try {
      const res = await api.post<ReplayResult>(
        `/adapters/${encodeURIComponent(d.source)}/deliveries/${encodeURIComponent(d.delivery_id)}/replay`,
        {}
      );
      const suffix = res.reason ? ` (${res.reason})` : "";
      const pausedNote = api.paused ? " Resume updates to see it." : "";
      setFeedback({
        kind: "done",
        message: `Replayed ${d.delivery_id}: ${label(res.result)}${suffix}.${pausedNote}`,
      });
      poll.refresh();
    } catch (err) {
      if (err instanceof ApiError && err.status === 401) {
        api.refused();
        return;
      }
      const message =
        err instanceof ApiError
          ? `Could not replay ${d.delivery_id}: ${err.message.replace(/\.$/, "")}.`
          : `Could not replay ${d.delivery_id}: could not reach the server. Check the connection and try again.`;
      setFeedback({ kind: "failed", message });
    } finally {
      pendingRef.current = null;
      setPending(null);
    }
  };

  const filtered = Boolean(filter.source || filter.result);

  return (
    <>
      <h1 tabIndex={-1}>Adapters</h1>
      {data ? (
        <p className="meta">
          Configured sources:{" "}
          {data.adapters.map((a, i) => (
            <Fragment key={a}>
              {i > 0 ? ", " : null}
              <code>{a}</code>
            </Fragment>
          ))}
        </p>
      ) : null}
      <form
        key={`${filter.source}\n${filter.result}`}
        className="filters"
        onSubmit={apply}
        aria-label="Filter deliveries"
      >
        <label>
          Source{" "}
          <select ref={sourceField} name="source" defaultValue={filter.source}>
            <option value="">All sources</option>
            {sources.map((s) => (
              <option key={s} value={s}>
                {s}
              </option>
            ))}
          </select>
        </label>
        <label>
          Result{" "}
          <select name="result" defaultValue={filter.result}>
            <option value="">All results</option>
            {RESULTS.map((r) => (
              <option key={r.value} value={r.value}>
                {r.text}
              </option>
            ))}
          </select>
        </label>
        <button type="submit">Filter</button>
      </form>
      {filtered ? (
        <p className="filtered">
          Showing only deliveries{filter.source ? ` from ${filter.source}` : ""}
          {filter.result ? ` with result ${label(filter.result)}` : ""}.{" "}
          <button type="button" onClick={clear}>
            Clear filters
          </button>
        </p>
      ) : null}
      <Status error={poll.error} updated={poll.updated} paused={poll.paused} />
      <section aria-labelledby="deliveries-heading">
        <h2 id="deliveries-heading">
          Deliveries {data ? <span className="count">{data.deliveries.length}</span> : null}
        </h2>
        <div className="replay-feedback">
          <p role="status">
            {feedback.kind === "done" || feedback.kind === "pending" ? feedback.message : ""}
          </p>
          <p role="alert" className="error">
            {feedback.kind === "failed" ? feedback.message : ""}
          </p>
        </div>
        {data && data.deliveries.length === 0 ? (
          <p className="empty">
            {filtered
              ? "No deliveries match these filters."
              : "No deliveries have been recorded yet. Webhook deliveries and API enqueues appear here as they arrive."}
          </p>
        ) : null}
        {data && data.deliveries.length > 0 ? (
          <ul className="deliveries" aria-labelledby="deliveries-heading">
            {data.deliveries.map((d) => {
              const key = deliveryKey(d);
              const isPending = pending === key;
              return (
                <li key={key} className="card">
                  <div className="delivery-head">
                    <State state={d.result} />
                    <span>{d.source}</span>
                    <code>{d.delivery_id}</code>
                    <span className="meta">
                      <Time at={d.received_at} />
                    </span>
                    {d.actor ? <span className="meta">by {d.actor}</span> : null}
                    <button
                      type="button"
                      className="replay-btn"
                      aria-label={
                        isPending
                          ? `Replaying delivery ${d.delivery_id} from ${d.source}…`
                          : `Replay delivery ${d.delivery_id} from ${d.source}`
                      }
                      aria-disabled={isPending || undefined}
                      onClick={() => void replay(d)}
                    >
                      {isPending ? "Replaying…" : "Replay"}
                    </button>
                  </div>
                  {d.error ? (
                    <Block className="reason" label={`Delivery reason for ${d.delivery_id}`}>
                      {d.error}
                    </Block>
                  ) : null}
                </li>
              );
            })}
          </ul>
        ) : null}
      </section>
    </>
  );
}
