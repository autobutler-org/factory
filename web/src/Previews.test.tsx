import { fireEvent, screen, waitFor, within } from "@testing-library/react";
import type { Preview } from "./api";
import { ITEM_ID } from "./fixtures";
import { Previews } from "./Previews";
import { mockAPI, renderWithAPI, Reply } from "./testing";

function makePreview(overrides: Partial<Preview> = {}): Preview {
  return {
    id: "prev-1",
    work_item_id: ITEM_ID,
    step_id: "step-preview",
    repo: "autobutler-org/web",
    branch: "feat/preview",
    commit_sha: "deadbeef1234567890",
    pod_name: "worker-prev1-pod",
    port: 3000,
    url: "https://worker-prev1-pod.preview.factory.test",
    state: "ready",
    stop_reason: "",
    created_at: "2026-11-20T10:00:00Z",
    ready_at: "2026-11-20T10:01:00Z",
    expires_at: new Date(Date.now() + 3 * 3600 * 1000).toISOString(),
    stopped_at: null,
    first_opened_by: "",
    first_opened_at: null,
    ...overrides,
  };
}

test("renders nothing when the item has no previews", async () => {
  const fetchMock = mockAPI({ [`/work/${ITEM_ID}/previews`]: { previews: [] } });
  renderWithAPI(<Previews id={ITEM_ID} />);
  await waitFor(() => expect(fetchMock).toHaveBeenCalled());
  expect(screen.queryByRole("region", { name: "Previews" })).toBeNull();
});

test("shows load error when previews fail to load", async () => {
  mockAPI({
    [`/work/${ITEM_ID}/previews`]: new Reply(500, {
      error: { code: "internal", message: "database offline" },
    }),
  });
  renderWithAPI(<Previews id={ITEM_ID} />);
  const section = await screen.findByRole("region", { name: "Previews" });
  expect(within(section).getByText(/database offline/)).toBeInTheDocument();
});

test("renders active preview with link, time remaining, commit, and Stop button", async () => {
  const ready = makePreview();
  mockAPI({ [`/work/${ITEM_ID}/previews`]: { previews: [ready] } });
  renderWithAPI(<Previews id={ITEM_ID} />);

  const section = await screen.findByRole("region", { name: "Previews" });
  expect(within(section).getByText("autobutler-org/web")).toBeInTheDocument();
  expect(within(section).getByText("ready")).toBeInTheDocument();
  const link = within(section).getByRole("link", { name: ready.url });
  expect(link).toHaveAttribute("href", ready.url);
  expect(link).toHaveAttribute("target", "_blank");
  expect(link).toHaveAttribute("rel", "noopener noreferrer");
  expect(within(section).getByText(/left/)).toBeInTheDocument();
  expect(within(section).getByText(ready.commit_sha)).toBeInTheDocument();
  expect(
    within(section).getByRole("button", { name: "Stop preview for autobutler-org/web" })
  ).toBeInTheDocument();
});

test("stopping a preview posts stop, prevents double submit, and refreshes", async () => {
  const ready = makePreview();
  let resolveStop!: (value: { stopped: Preview[] }) => void;
  const routes: Record<string, unknown> = {
    [`/work/${ITEM_ID}/previews`]: { previews: [ready] },
    [`/work/${ITEM_ID}/previews/stop`]: new Promise<{ stopped: Preview[] }>((r) => {
      resolveStop = r;
    }),
  };
  const fetchMock = mockAPI(routes);
  renderWithAPI(<Previews id={ITEM_ID} />);

  const btn = await screen.findByRole("button", { name: "Stop preview for autobutler-org/web" });
  fireEvent.click(btn);
  // Second press while pending sends nothing.
  fireEvent.click(btn);
  const stopCalls = () =>
    fetchMock.mock.calls.filter(([u]) => String(u).endsWith(`/work/${ITEM_ID}/previews/stop`));
  expect(stopCalls()).toHaveLength(1);
  expect(btn).toHaveAttribute("aria-disabled", "true");

  const callsBefore = fetchMock.mock.calls.length;
  resolveStop({ stopped: [{ ...ready, state: "stopped", stop_reason: "stopped" }] });

  expect(await screen.findByRole("status")).toHaveTextContent(
    "Stopped preview for autobutler-org/web."
  );
  await waitFor(() => expect(fetchMock.mock.calls.length).toBeGreaterThan(callsBefore));
});

test("stopped and failed previews show stop reason, hide URL, and offer Restart", async () => {
  const longReason = "preview server exited with code 1: " + "x".repeat(150);
  const failed = makePreview({
    id: "prev-failed",
    state: "failed",
    stop_reason: longReason,
  });
  const olderStopped = makePreview({
    id: "prev-old",
    state: "stopped",
    stop_reason: "restarted",
  });
  const fetchMock = mockAPI({
    [`/work/${ITEM_ID}/previews`]: { previews: [failed, olderStopped] },
    [`/work/${ITEM_ID}/previews/start`]: { step: { id: "step-preview", state: "ready" } },
  });
  renderWithAPI(<Previews id={ITEM_ID} />);

  const section = await screen.findByRole("region", { name: "Previews" });
  expect(within(section).queryByRole("link")).toBeNull();
  expect(
    within(section).getByRole("region", { name: "Stop reason for autobutler-org/web" })
  ).toHaveTextContent(longReason);
  expect(within(section).getByText("Reason: restarted")).toBeInTheDocument();

  // Only the newest preview for the repo renders an action button.
  const buttons = within(section).getAllByRole("button");
  expect(buttons).toHaveLength(1);
  expect(buttons[0]).toHaveAccessibleName("Restart preview for autobutler-org/web");

  fireEvent.click(buttons[0]);
  expect(await screen.findByRole("status")).toHaveTextContent(
    "Restarted preview for autobutler-org/web."
  );
  const startCall = fetchMock.mock.calls.find(([u]) =>
    String(u).endsWith(`/work/${ITEM_ID}/previews/start`)
  );
  expect(startCall).toBeDefined();
  expect(JSON.parse(String((startCall?.[1] as RequestInit).body))).toEqual({
    repo: "autobutler-org/web",
  });
});

test("401 calls refused and 409 shows alert and refreshes", async () => {
  const ready = makePreview();
  const routes: Record<string, unknown> = {
    [`/work/${ITEM_ID}/previews`]: { previews: [ready] },
    [`/work/${ITEM_ID}/previews/stop`]: new Reply(409, {
      error: { code: "conflict", message: "item state changed" },
    }),
  };
  const fetchMock = mockAPI(routes);
  const refused = vi.fn();
  renderWithAPI(<Previews id={ITEM_ID} />, refused);

  const btn = await screen.findByRole("button", { name: "Stop preview for autobutler-org/web" });
  const callsBefore = fetchMock.mock.calls.length;
  fireEvent.click(btn);
  expect(await screen.findByRole("alert")).toHaveTextContent(
    "Could not stop preview for autobutler-org/web: item state changed."
  );
  await waitFor(() => expect(fetchMock.mock.calls.length).toBeGreaterThan(callsBefore));

  routes[`/work/${ITEM_ID}/previews/stop`] = new Reply(401, {
    error: { code: "unauthorized", message: "token expired" },
  });
  fireEvent.click(btn);
  await waitFor(() => expect(refused).toHaveBeenCalledTimes(1));
});
