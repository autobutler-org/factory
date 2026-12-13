import { useContext, useRef, useState } from "react";
import { ApiError, type Preview, type PreviewsResponse, type StopPreviewResponse } from "./api";
import { Block, State, Status, timeRemaining } from "./format";
import { ApiContext, usePoll } from "./poll";

type Feedback = { kind: "idle" } | { kind: "pending" | "done" | "failed"; message: string };

const IDLE: Feedback = { kind: "idle" };
const LONG_REASON = 120;

function isActive(state: string): boolean {
  return state === "starting" || state === "ready";
}

function failureMessage(action: "restart" | "stop", repo: string, err: unknown): string {
  if (err instanceof ApiError) {
    const detail = err.message.replace(/\.$/, "");
    if (err.status === 409) {
      return `Could not ${action} preview for ${repo}: ${detail}. The preview list has been refreshed; try again if needed.`;
    }
    return `Could not ${action} preview for ${repo}: ${detail}. Fix the cause or refresh the page to try again.`;
  }
  return `Could not ${action} preview for ${repo}: could not reach the server. Check the connection and try again.`;
}

// Previews polls GET /work/{id}/previews and shows live and recent previews
// with Stop and Restart actions. Non-preview work items render nothing.
export function Previews({ id }: { id: string }) {
  const api = useContext(ApiContext);
  if (!api) throw new Error("Previews needs an ApiContext");

  const poll = usePoll(`previews/${id}`, (get, signal) =>
    get<PreviewsResponse>(`/work/${encodeURIComponent(id)}/previews`, signal)
  );
  const { data, error } = poll;
  const [pendingIDs, setPendingIDs] = useState<ReadonlySet<string>>(() => new Set());
  const pendingRef = useRef<Set<string>>(new Set());
  const [feedback, setFeedback] = useState<Feedback>(IDLE);

  const previews = data?.previews ?? [];
  if (!error && previews.length === 0) {
    return null;
  }

  const runAction = async (p: Preview, action: "restart" | "stop") => {
    if (pendingRef.current.has(p.id)) return;
    pendingRef.current.add(p.id);
    setPendingIDs(new Set(pendingRef.current));
    setFeedback({
      kind: "pending",
      message:
        action === "stop" ? `Stopping preview for ${p.repo}…` : `Restarting preview for ${p.repo}…`,
    });
    try {
      const pausedNote = api.paused ? " Resume updates to see it." : "";
      if (action === "stop") {
        const res = await api.post<StopPreviewResponse>(
          `/work/${encodeURIComponent(id)}/previews/stop`,
          { repo: p.repo }
        );
        const message =
          res.stopped.length > 0
            ? `Stopped preview for ${p.repo}.${pausedNote}`
            : `Preview for ${p.repo} was already stopped.${pausedNote}`;
        setFeedback({ kind: "done", message });
      } else {
        await api.post(`/work/${encodeURIComponent(id)}/previews/start`, { repo: p.repo });
        setFeedback({
          kind: "done",
          message: `Restarted preview for ${p.repo}.${pausedNote}`,
        });
      }
      poll.refresh();
    } catch (err) {
      if (err instanceof ApiError && err.status === 401) {
        api.refused();
        return;
      }
      if (err instanceof ApiError && err.status === 409) {
        poll.refresh();
      }
      setFeedback({ kind: "failed", message: failureMessage(action, p.repo, err) });
    } finally {
      pendingRef.current.delete(p.id);
      setPendingIDs(new Set(pendingRef.current));
    }
  };

  const seenRepos = new Set<string>();

  return (
    <section aria-labelledby="previews">
      <h2 id="previews">Previews</h2>
      {error ? <Status error={poll.error} updated={poll.updated} paused={poll.paused} /> : null}
      <div className="preview-feedback">
        <p role="status">
          {feedback.kind === "done" || feedback.kind === "pending" ? feedback.message : ""}
        </p>
        <p role="alert" className="error">
          {feedback.kind === "failed" ? feedback.message : ""}
        </p>
      </div>
      {previews.length > 0 ? (
        <ul className="previews">
          {previews.map((p) => {
            const repoKey = p.repo.toLowerCase();
            const isLatestForRepo = !seenRepos.has(repoKey);
            seenRepos.add(repoKey);
            const active = isActive(p.state);
            const isPending = pendingIDs.has(p.id);
            return (
              <li key={p.id} className="card">
                <div className="preview-head">
                  <strong>{p.repo}</strong>
                  <State state={p.state} />
                  {isLatestForRepo ? (
                    active ? (
                      <button
                        type="button"
                        className="preview-action"
                        aria-label={
                          isPending
                            ? `Stopping preview for ${p.repo}`
                            : `Stop preview for ${p.repo}`
                        }
                        aria-disabled={isPending || undefined}
                        onClick={() => void runAction(p, "stop")}
                      >
                        {isPending ? "Stopping…" : "Stop"}
                      </button>
                    ) : (
                      <button
                        type="button"
                        className="preview-action"
                        aria-label={
                          isPending
                            ? `Restarting preview for ${p.repo}`
                            : `Restart preview for ${p.repo}`
                        }
                        aria-disabled={isPending || undefined}
                        onClick={() => void runAction(p, "restart")}
                      >
                        {isPending ? "Restarting…" : "Restart"}
                      </button>
                    )
                  ) : null}
                </div>
                {active && p.url ? (
                  <p>
                    <a href={p.url} target="_blank" rel="noopener noreferrer">
                      {p.url}
                    </a>{" "}
                    <span className="meta">(opens in new tab)</span>
                  </p>
                ) : null}
                {active || p.commit_sha || p.branch ? (
                  <p className="meta">
                    {active ? <span className="number">{timeRemaining(p.expires_at)}</span> : null}
                    {active && p.commit_sha ? " · " : null}
                    {p.commit_sha ? (
                      <>
                        commit <code>{p.commit_sha}</code>
                      </>
                    ) : null}
                    {p.branch ? (
                      <>
                        {active || p.commit_sha ? " · " : null}
                        branch <code>{p.branch}</code>
                      </>
                    ) : null}
                  </p>
                ) : null}
                {!active && p.stop_reason ? (
                  p.stop_reason.length > LONG_REASON ? (
                    <Block className="reason" label={`Stop reason for ${p.repo}`}>
                      {p.stop_reason}
                    </Block>
                  ) : (
                    <p className="meta">Reason: {p.stop_reason}</p>
                  )
                ) : null}
              </li>
            );
          })}
        </ul>
      ) : null}
    </section>
  );
}
