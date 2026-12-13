import { render, screen, waitFor, within } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { Adapters } from "./Adapters";
import { getter, poster, type DeliveriesResponse } from "./api";
import { ApiContext } from "./poll";
import { mockAPI, renderWithAPI, Reply } from "./testing";

const emptyResponse: DeliveriesResponse = {
  adapters: ["api", "github"],
  deliveries: [],
};

const sampleResponse: DeliveriesResponse = {
  adapters: ["api", "github"],
  deliveries: [
    {
      source: "github",
      delivery_id: "gh-101",
      received_at: "2026-12-01T10:00:00Z",
      processed_at: "2026-12-01T10:00:01Z",
      result: "rejected",
      error: "owner not allowed: evil-org",
      actor: "",
    },
    {
      source: "api",
      delivery_id: "work-abc",
      received_at: "2026-12-01T09:55:00Z",
      processed_at: "2026-12-01T09:55:01Z",
      result: "applied",
      error: "",
      actor: "user/alice",
    },
    {
      source: "github",
      delivery_id: "gh-100",
      received_at: "2026-12-01T09:50:00Z",
      processed_at: null,
      result: "processing",
      error: "",
      actor: "",
    },
  ],
};

test("shows configured adapters and empty state when no deliveries exist", async () => {
  mockAPI({ "/adapters/deliveries": emptyResponse });
  renderWithAPI(<Adapters />);

  expect(screen.getByRole("heading", { level: 1, name: "Adapters" })).toBeInTheDocument();
  expect(await screen.findByText(/No deliveries have been recorded yet\./)).toBeInTheDocument();
  expect(screen.getByText(/Configured sources:/)).toHaveTextContent(
    "Configured sources: api, github"
  );
  expect(screen.queryByRole("button", { name: "Clear filters" })).not.toBeInTheDocument();
});

test("filtering queries the API, shows filtered empty state, and Clear filters resets", async () => {
  const fetch = mockAPI({
    "/adapters/deliveries": sampleResponse,
    "/adapters/deliveries?source=github&result=error": emptyResponse,
  });
  renderWithAPI(<Adapters />);
  await screen.findByText("gh-101");

  await userEvent.selectOptions(screen.getByLabelText("Source"), "github");
  await userEvent.selectOptions(screen.getByLabelText("Result"), "error");
  await userEvent.click(screen.getByRole("button", { name: "Filter" }));

  expect(await screen.findByText("No deliveries match these filters.")).toBeInTheDocument();
  expect(
    screen.getByText(/Showing only deliveries from github with result error\./)
  ).toBeInTheDocument();

  fetch.mockClear();
  await userEvent.click(screen.getByRole("button", { name: "Clear filters" }));
  const sourceSelect = screen.getByLabelText("Source");
  expect(sourceSelect).toHaveValue("");
  expect(sourceSelect).toHaveFocus();
  await waitFor(() =>
    expect(fetch).toHaveBeenCalledWith("/api/v1/adapters/deliveries", expect.anything())
  );
  expect(await screen.findByText("gh-101")).toBeInTheDocument();
});

test("lists deliveries with state, actor, reason block, and unique replay buttons", async () => {
  mockAPI({ "/adapters/deliveries": sampleResponse });
  renderWithAPI(<Adapters />);

  const list = await screen.findByRole("list", { name: /^Deliveries/ });
  expect(screen.getByRole("heading", { level: 2, name: "Deliveries 3" })).toBeInTheDocument();
  expect(within(list).getAllByRole("listitem")).toHaveLength(3);
  expect(within(list).getByText("gh-101")).toBeInTheDocument();
  expect(within(list).getByText("rejected")).toBeInTheDocument();
  expect(within(list).getByText("applied")).toBeInTheDocument();
  expect(within(list).getByText("processing")).toBeInTheDocument();
  expect(within(list).getByText(/by user\/alice/)).toBeInTheDocument();

  const reason = within(list).getByRole("region", { name: "Delivery reason for gh-101" });
  expect(reason).toHaveTextContent("owner not allowed: evil-org");
  expect(
    within(list).queryByRole("region", { name: "Delivery reason for work-abc" })
  ).not.toBeInTheDocument();

  expect(
    within(list).getByRole("button", { name: "Replay delivery gh-101 from github" })
  ).toBeInTheDocument();
  expect(
    within(list).getByRole("button", { name: "Replay delivery work-abc from api" })
  ).toBeInTheDocument();
});

test("replay is pending while in flight, ignores double clicks, announces result, and refreshes", async () => {
  let settle: (v: unknown) => void = () => {};
  const replayPath = "/adapters/github/deliveries/gh-101/replay";
  const routes: Record<string, unknown> = {
    "/adapters/deliveries": sampleResponse,
    [replayPath]: new Promise((resolve) => (settle = resolve)),
  };
  const fetch = mockAPI(routes);
  renderWithAPI(<Adapters />);

  const section = await screen.findByRole("region", { name: /^Deliveries/ });
  const btn = within(section).getByRole("button", { name: "Replay delivery gh-101 from github" });
  await userEvent.click(btn);

  const pendingBtn = within(section).getByRole("button", {
    name: "Replaying delivery gh-101 from github…",
  });
  expect(pendingBtn).toHaveAttribute("aria-disabled", "true");
  expect(within(section).getByRole("status")).toHaveTextContent("Replaying gh-101…");

  // Second click while pending sends nothing.
  await userEvent.click(pendingBtn);
  const posts = fetch.mock.calls.filter(
    ([input, init]) => String(input) === `/api/v1${replayPath}` && init?.method === "POST"
  );
  expect(posts).toHaveLength(1);

  const getsBefore = fetch.mock.calls.filter(
    ([input, init]) => String(input) === "/api/v1/adapters/deliveries" && !init?.method
  ).length;
  settle({ result: "applied", reason: "" });

  expect(await within(section).findByRole("status")).toHaveTextContent("Replayed gh-101: applied.");
  await waitFor(() => {
    const getsAfter = fetch.mock.calls.filter(
      ([input, init]) => String(input) === "/api/v1/adapters/deliveries" && !init?.method
    ).length;
    expect(getsAfter).toBeGreaterThan(getsBefore);
  });
  expect(
    within(section).getByRole("button", { name: "Replay delivery gh-101 from github" })
  ).not.toHaveAttribute("aria-disabled");
});

test("replay failure (403/500) announces the server error in the alert region", async () => {
  mockAPI({
    "/adapters/deliveries": sampleResponse,
    "/adapters/github/deliveries/gh-101/replay": new Reply(403, {
      error: { code: "insufficient_scope", message: "needs the work:write scope" },
    }),
  });
  renderWithAPI(<Adapters />);

  const btn = await screen.findByRole("button", { name: "Replay delivery gh-101 from github" });
  await userEvent.click(btn);

  expect(await screen.findByRole("alert")).toHaveTextContent(
    "Could not replay gh-101: needs the work:write scope."
  );
  expect(
    screen.getByRole("button", { name: "Replay delivery gh-101 from github" })
  ).not.toHaveAttribute("aria-disabled");
});

test("replay 401 calls refused", async () => {
  const refused = vi.fn();
  mockAPI({
    "/adapters/deliveries": sampleResponse,
    "/adapters/github/deliveries/gh-101/replay": new Reply(401, {
      error: { code: "unauthorized", message: "token expired" },
    }),
  });
  renderWithAPI(<Adapters />, refused);

  const btn = await screen.findByRole("button", { name: "Replay delivery gh-101 from github" });
  await userEvent.click(btn);

  await waitFor(() => expect(refused).toHaveBeenCalledTimes(1));
});

test("shows poll error and respects paused updates", async () => {
  const routes: Record<string, unknown> = {
    "/adapters/deliveries": new Reply(503, {
      error: { code: "unavailable", message: "database unavailable" },
    }),
  };
  mockAPI(routes);
  const ui = (paused: boolean) => (
    <ApiContext.Provider
      value={{ get: getter("t0ken"), post: poster("t0ken"), refused: () => {}, paused }}
    >
      <Adapters />
    </ApiContext.Provider>
  );
  const { rerender } = render(ui(false));

  const statuses = await screen.findAllByRole("status");
  expect(
    statuses.some((el) =>
      el.textContent?.includes(
        "Could not load: database unavailable. Trying again every 5 seconds."
      )
    )
  ).toBe(true);

  rerender(ui(true));
  expect(screen.getByText(/Resume updates to try again\./)).toBeInTheDocument();
});
