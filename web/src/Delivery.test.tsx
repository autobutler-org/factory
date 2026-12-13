import { render, screen, within } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { getter, poster, type DoraReport } from "./api";
import { Delivery } from "./Delivery";
import { ApiContext } from "./poll";
import { Reply, renderWithAPI } from "./testing";

const fullReport: DoraReport = {
  repo: "autobutler-org/quark",
  from: "2026-11-02T00:00:00Z",
  to: "2026-12-02T00:00:00Z",
  total: {
    deployments: 12,
    deployment_frequency: 0.4,
    lead_time: { count: 10, median: 14400, p90: 43200 },
    lead_time_end: "deployed",
    segments: {
      design: { count: 8, median: 7200, p90: 18000 },
      queue: { count: 10, median: 1800, p90: 3600 },
      build: { count: 10, median: 3600, p90: 7200 },
      review: { count: 10, median: 1800, p90: 9000 },
      release: { count: 10, median: 900, p90: 1800 },
    },
    flow: { count: 10, median: 18000, p90: 54000 },
    change_failure_rate: 0.25,
    recovery_time: { count: 2, median: 3600, p90: 7200 },
    open_failures: 1,
    rework_rate: 0.1,
    items: ["item-1", "item-2"],
  },
  groups: [],
  missing: [],
};

const partialReport: DoraReport = {
  repo: "autobutler-org/new-repo",
  from: "2026-11-02T00:00:00Z",
  to: "2026-12-02T00:00:00Z",
  total: {
    deployments: 0,
    deployment_frequency: null,
    lead_time: { count: 3, median: 7200, p90: 14400 },
    lead_time_end: "merged",
    segments: {
      design: null,
      queue: { count: 3, median: 600, p90: 1200 },
      build: { count: 3, median: 3600, p90: 7200 },
      review: { count: 3, median: 1800, p90: 3600 },
      release: null,
    },
    flow: null,
    change_failure_rate: null,
    recovery_time: null,
    open_failures: 0,
    rework_rate: null,
    items: [],
  },
  groups: [],
  missing: [
    "no production deployment of autobutler-org/new-repo has been recorded, so lead time stops at the merge.",
  ],
};

const groupedReport: DoraReport = {
  ...fullReport,
  group_by: "claimant_kind",
  groups: [
    {
      ...fullReport.total,
      group: "cluster",
      deployments: 9,
      deployment_frequency: 0.3,
    },
    {
      ...fullReport.total,
      group: "local",
      deployments: 3,
      deployment_frequency: 0.1,
      change_failure_rate: null,
      recovery_time: null,
      open_failures: 0,
    },
  ],
};

function mockDora(handler: (url: URL) => unknown) {
  return vi.spyOn(globalThis, "fetch").mockImplementation(async (input) => {
    const url = new URL(String(input), "http://factory.test");
    const hit = await handler(url);
    if (hit instanceof Error) throw hit;
    const reply = hit instanceof Reply ? hit : new Reply(200, hit);
    return new Response(JSON.stringify(reply.body), {
      status: reply.status,
      headers: { "Content-Type": "application/json" },
    });
  });
}

test("empty repository shows a prompt and does not query the API", () => {
  const fetch = mockDora(() => fullReport);
  renderWithAPI(<Delivery />);
  expect(screen.getByRole("heading", { level: 1, name: "Delivery" })).toBeInTheDocument();
  expect(screen.getByText(/Enter a repository/i)).toBeInTheDocument();
  expect(fetch).not.toHaveBeenCalled();
});

test("loads and displays a full DORA report, segments, and work item links", async () => {
  const fetch = mockDora((url) => {
    expect(url.pathname).toBe("/api/v1/metrics/dora");
    expect(url.searchParams.get("repo")).toBe("autobutler-org/quark");
    expect(url.searchParams.get("from")).toBeTruthy();
    expect(url.searchParams.get("to")).toBeTruthy();
    expect(url.searchParams.get("group_by")).toBeNull();
    return fullReport;
  });
  renderWithAPI(<Delivery />);

  await userEvent.type(screen.getByLabelText("Repository"), "autobutler-org/quark");
  await userEvent.click(screen.getByRole("button", { name: "Apply" }));

  const summary = await screen.findByRole("region", { name: "Summary" });
  expect(within(summary).getByText("0.4 / day")).toBeInTheDocument();
  expect(within(summary).getByText(/12 deployments/)).toBeInTheDocument();
  expect(within(summary).getByText("4h")).toBeInTheDocument();
  expect(within(summary).getByText("p90 12h · 10 changes · to deployed")).toBeInTheDocument();
  expect(within(summary).getByText("25%")).toBeInTheDocument();
  expect(within(summary).getByText("1h")).toBeInTheDocument();
  expect(within(summary).getByText(/1 open/)).toBeInTheDocument();
  expect(within(summary).getByText("5h")).toBeInTheDocument();
  expect(within(summary).getByText("p90 15h · 10 changes · ready to deployed")).toBeInTheDocument();
  expect(within(summary).getByText("10%")).toBeInTheDocument();

  const segments = screen.getByRole("region", { name: "Lead-time segments" });
  expect(within(segments).getByText("design")).toBeInTheDocument();
  expect(within(segments).getByText("release")).toBeInTheDocument();
  expect(within(segments).getByText("15m")).toBeInTheDocument();

  const items = screen.getByRole("region", { name: /Work items/ });
  expect(within(items).getByRole("link", { name: "item-1" })).toHaveAttribute(
    "href",
    "/work/item-1"
  );
  expect(within(items).getByRole("link", { name: "item-2" })).toHaveAttribute(
    "href",
    "/work/item-2"
  );
  expect(fetch).toHaveBeenCalledTimes(1);
});

test("shows missing-signal notices and Unavailable (never 0) for null metrics", async () => {
  mockDora(() => partialReport);
  renderWithAPI(<Delivery />);

  await userEvent.type(screen.getByLabelText("Repository"), "autobutler-org/new-repo");
  await userEvent.click(screen.getByRole("button", { name: "Apply" }));

  const notice = await screen.findByRole("region", { name: "Missing signals" });
  expect(notice).toHaveTextContent(
    /no production deployment of autobutler-org\/new-repo has been recorded/
  );

  const summary = screen.getByRole("region", { name: "Summary" });
  // Deployment frequency, change failure rate, recovery time, flow time, rework rate are all null.
  expect(within(summary).getAllByText("Unavailable")).toHaveLength(5);
  expect(within(summary).getByText(/to merged/)).toBeInTheDocument();
  expect(within(summary).queryByText("0 / day")).not.toBeInTheDocument();
  expect(within(summary).queryByText("0%")).not.toBeInTheDocument();

  const segments = screen.getByRole("region", { name: "Lead-time segments" });
  expect(within(segments).getAllByText("Unavailable")).toHaveLength(2);
});

test("renders per-group breakdown when group_by is selected", async () => {
  const fetch = mockDora((url) => {
    expect(url.searchParams.get("group_by")).toBe("claimant_kind");
    return groupedReport;
  });
  renderWithAPI(<Delivery />);

  await userEvent.type(screen.getByLabelText("Repository"), "autobutler-org/quark");
  await userEvent.selectOptions(screen.getByLabelText("Window"), "7");
  await userEvent.selectOptions(screen.getByLabelText("Group by"), "claimant_kind");
  await userEvent.click(screen.getByRole("button", { name: "Apply" }));

  const groups = await screen.findByRole("region", { name: "By claimant kind" });
  expect(within(groups).getByRole("heading", { name: "cluster" })).toBeInTheDocument();
  expect(within(groups).getByRole("heading", { name: "local" })).toBeInTheDocument();
  expect(within(groups).getByText("0.3 / day (9)")).toBeInTheDocument();

  // Window = 7 days: check from and to differ by ~7 days.
  const calledURL = new URL(String(fetch.mock.calls[0][0]), "http://factory.test");
  const diffDays =
    (new Date(calledURL.searchParams.get("to")!).getTime() -
      new Date(calledURL.searchParams.get("from")!).getTime()) /
    86_400_000;
  expect(diffDays).toBeCloseTo(7, 3);
});

test("surfaces load error, handles 401 by calling refused, and respects paused updates", async () => {
  const refused = vi.fn();
  const routes = { mode: "error" as "error" | "unauthorized" | "ok" };
  const fetch = mockDora(() => {
    if (routes.mode === "error") {
      return new Reply(500, { error: { code: "internal", message: "database failed" } });
    }
    if (routes.mode === "unauthorized") {
      return new Reply(401, { error: { code: "unauthorized", message: "send the token" } });
    }
    return fullReport;
  });

  const { rerender } = render(
    <ApiContext.Provider value={{ get: getter("t0ken"), post: poster("t0ken"), refused }}>
      <Delivery />
    </ApiContext.Provider>
  );

  await userEvent.type(screen.getByLabelText("Repository"), "autobutler-org/quark");
  await userEvent.click(screen.getByRole("button", { name: "Apply" }));

  expect(await screen.findByRole("status")).toHaveTextContent(
    "Could not load: database failed. Trying again every 5 seconds."
  );

  // Paused stops updates and displays paused status.
  rerender(
    <ApiContext.Provider
      value={{ get: getter("t0ken"), post: poster("t0ken"), refused, paused: true }}
    >
      <Delivery />
    </ApiContext.Provider>
  );
  expect(screen.getByRole("status")).toHaveTextContent(/Resume updates to try again\./);
  const callsWhilePaused = fetch.mock.calls.length;

  // Resuming with 401 calls refused.
  routes.mode = "unauthorized";
  rerender(
    <ApiContext.Provider
      value={{ get: getter("t0ken"), post: poster("t0ken"), refused, paused: false }}
    >
      <Delivery />
    </ApiContext.Provider>
  );
  await vi.waitFor(() => expect(refused).toHaveBeenCalledTimes(1));
  expect(fetch.mock.calls.length).toBeGreaterThan(callsWhilePaused);
});
