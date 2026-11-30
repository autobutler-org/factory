import { render, screen, waitFor, within } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { moveName, NewWorkItem } from "./Actions";
import { getter, poster } from "./api";
import { failedItem, itemRoutes, ITEM_ID } from "./fixtures";
import { ApiContext } from "./poll";
import { mockAPI, renderWithAPI, Reply } from "./testing";
import { WorkItemPage } from "./WorkItem";

const ITEM = `/work/${ITEM_ID}`;
const MOVE = `${ITEM}/transitions`;
const unauthorized = new Reply(401, { error: { code: "unauthorized", message: "send the token" } });
const offline = () => new TypeError("Failed to fetch");

// posts returns the JSON bodies POSTed to path.
function posts(fetch: ReturnType<typeof mockAPI>, path: string) {
  return fetch.mock.calls
    .filter(([input, init]) => String(input) === `/api/v1${path}` && init?.method === "POST")
    .map(([, init]) => ({
      body: JSON.parse(String(init?.body)),
      headers: init?.headers as Record<string, string>,
    }));
}

const gets = (fetch: ReturnType<typeof mockAPI>, path: string) =>
  fetch.mock.calls.filter(([input, init]) => String(input) === `/api/v1${path}` && !init?.method)
    .length;

async function openMove() {
  return screen.findByRole("form", { name: "Move" });
}

async function move(form: HTMLElement, to: string, reason: string) {
  await userEvent.click(within(form).getByRole("radio", { name: to }));
  if (reason) await userEvent.type(within(form).getByRole("textbox", { name: "Reason" }), reason);
  await userEvent.click(within(form).getByRole("button", { name: "Move" }));
}

describe("moving an item", () => {
  test("offers only the moves the server allows, worded as people say them", async () => {
    mockAPI(itemRoutes());
    renderWithAPI(<WorkItemPage id={ITEM_ID} />);
    const form = await openMove();
    expect(
      within(form)
        .getAllByRole("radio")
        .map((r) => r.closest("label")?.textContent)
    ).toEqual([" ready (re-queue it)", " won't fix"]);
  });

  test("names a move back to ready by where the item is", () => {
    expect(moveName("in_progress", "ready")).toBe("ready (release it)");
    expect(moveName("completed", "ready")).toBe("ready (reopen it)");
    expect(moveName("wont_fix", "ready")).toBe("ready (reopen it)");
    expect(moveName("failed", "ready")).toBe("ready (re-queue it)");
    expect(moveName("blocked", "ready")).toBe("ready (re-queue it)");
    expect(moveName("design", "ready")).toBe("ready");
    expect(moveName("ready", "wont_fix")).toBe("won't fix");
  });

  test("an item with no allowed move says so", async () => {
    mockAPI(itemRoutes({ ...failedItem, item: { ...failedItem.item, allowed_transitions: [] } }));
    renderWithAPI(<WorkItemPage id={ITEM_ID} />);
    const section = await screen.findByRole("region", { name: "Move" });
    expect(section).toHaveTextContent("No move is allowed from failed right now.");
    expect(within(section).queryByRole("button")).toBeNull();
  });

  test("is pending while the server answers, then moves, says so and loads the new moves", async () => {
    let answer: (v: unknown) => void = () => {};
    const routes: Record<string, unknown> = {
      ...itemRoutes(),
      [MOVE]: new Promise((resolve) => (answer = resolve)),
    };
    const fetch = mockAPI(routes);
    renderWithAPI(<WorkItemPage id={ITEM_ID} />);
    const form = await openMove();
    await move(form, "ready (re-queue it)", "the flaky test is fixed");

    const button = within(form).getByRole("button", { name: "Moving…" });
    expect(button).toHaveAttribute("aria-disabled", "true");
    expect(within(form).getByRole("status")).toHaveTextContent("Sending…");
    // A second press while pending sends nothing more.
    await userEvent.click(button);
    expect(posts(fetch, MOVE)).toEqual([
      {
        body: { to: "ready", reason: "the flaky test is fixed" },
        headers: expect.objectContaining({ "Content-Type": "application/json" }),
      },
    ]);

    const ready = {
      ...failedItem.item,
      state: "ready",
      allowed_transitions: ["design", "blocked"],
    };
    routes[ITEM] = ready;
    const before = gets(fetch, ITEM);
    answer(ready);
    expect(await within(form).findByRole("status")).toHaveTextContent("Moved to ready.");
    await waitFor(() => expect(gets(fetch, ITEM)).toBeGreaterThan(before));
    await waitFor(() =>
      expect(
        within(form)
          .getAllByRole("radio")
          .map((r) => r.getAttribute("value"))
      ).toEqual(["design", "blocked"])
    );
    expect(within(form).getByRole("textbox", { name: "Reason" })).toHaveValue("");
    expect(within(form).getByRole("button", { name: "Move" })).not.toHaveAttribute("aria-disabled");
  });

  test("a move while updates are paused says the page shows it once they resume", async () => {
    mockAPI({ ...itemRoutes(), [MOVE]: failedItem.item });
    // The page loads once, then updates are paused before the move.
    const { rerender } = render(
      <ApiContext.Provider value={{ get: getter("t"), post: poster("t"), refused: () => {} }}>
        <WorkItemPage id={ITEM_ID} />
      </ApiContext.Provider>
    );
    const form = await openMove();
    rerender(
      <ApiContext.Provider
        value={{ get: getter("t"), post: poster("t"), refused: () => {}, paused: true }}
      >
        <WorkItemPage id={ITEM_ID} />
      </ApiContext.Provider>
    );
    await move(form, "won't fix", "not needed");
    expect(await within(form).findByRole("status")).toHaveTextContent(
      "Moved to won't fix. Resume updates to see it."
    );
  });

  test("asks for a state and a reason before sending", async () => {
    const fetch = mockAPI(itemRoutes());
    renderWithAPI(<WorkItemPage id={ITEM_ID} />);
    const form = await openMove();

    await userEvent.click(within(form).getByRole("button", { name: "Move" }));
    expect(within(form).getByRole("alert")).toHaveTextContent("Choose the state to move it to.");
    expect(within(form).getByRole("radiogroup", { name: "Move to" })).toHaveAttribute(
      "aria-invalid",
      "true"
    );
    expect(within(form).getAllByRole("radio")[0]).toHaveFocus();

    await move(form, "won't fix", "");
    expect(within(form).getByRole("alert")).toHaveTextContent("Write a reason.");
    const reason = within(form).getByRole("textbox", { name: "Reason" });
    expect(reason).toHaveAttribute("aria-invalid", "true");
    expect(reason).toHaveFocus();
    expect(posts(fetch, MOVE)).toEqual([]);
  });

  test("shows the server's reason for an invalid request and keeps the reason typed", async () => {
    mockAPI({
      ...itemRoutes(),
      [MOVE]: new Reply(422, {
        error: { code: "invalid_request", message: "invalid input: reason is too long." },
      }),
    });
    renderWithAPI(<WorkItemPage id={ITEM_ID} />);
    const form = await openMove();
    await move(form, "won't fix", "not needed");
    expect(await within(form).findByRole("alert")).toHaveTextContent(
      /^invalid input: reason is too long\.$/
    );
    expect(within(form).getByRole("textbox", { name: "Reason" })).toHaveValue("not needed");
  });

  test("a move refused because the item changed shows why and offers the moves allowed now", async () => {
    const routes: Record<string, unknown> = {
      ...itemRoutes(),
      [MOVE]: new Reply(409, {
        error: {
          code: "illegal_transition",
          message: "illegal transition from ready to wont_fix (allowed: [in_progress design])",
          current_state: "ready",
          allowed: ["in_progress", "design"],
        },
      }),
    };
    const fetch = mockAPI(routes);
    renderWithAPI(<WorkItemPage id={ITEM_ID} />);
    const form = await openMove();
    // Someone else re-queued it meanwhile.
    routes[ITEM] = { ...failedItem.item, state: "ready", allowed_transitions: ["in_progress"] };
    const before = gets(fetch, ITEM);
    await move(form, "won't fix", "duplicate of #12");

    expect(await within(form).findByRole("alert")).toHaveTextContent(
      "The server refused the move: illegal transition from ready to wont_fix (allowed: [in_progress design]). The item may have changed; the moves below are the ones allowed now."
    );
    await waitFor(() => expect(gets(fetch, ITEM)).toBeGreaterThan(before));
    await waitFor(() =>
      expect(
        within(form)
          .getAllByRole("radio")
          .map((r) => r.getAttribute("value"))
      ).toEqual(["in_progress"])
    );
    expect(within(form).getByRole("radio", { name: "in progress" })).not.toBeChecked();
    expect(within(form).getByRole("textbox", { name: "Reason" })).toHaveValue("duplicate of #12");
  });

  test("a refused token hands back to the token prompt", async () => {
    mockAPI({ ...itemRoutes(), [MOVE]: unauthorized });
    const refused = vi.fn();
    renderWithAPI(<WorkItemPage id={ITEM_ID} />, refused);
    const form = await openMove();
    await move(form, "won't fix", "not needed");
    await waitFor(() => expect(refused).toHaveBeenCalled());
  });

  test("a server that cannot be reached says so and keeps the reason", async () => {
    mockAPI({ ...itemRoutes(), [MOVE]: offline() });
    renderWithAPI(<WorkItemPage id={ITEM_ID} />);
    const form = await openMove();
    await move(form, "won't fix", "not needed");
    expect(await within(form).findByRole("alert")).toHaveTextContent(
      "Could not reach the server. Check the connection and try again; what you entered is kept."
    );
    expect(within(form).getByRole("textbox", { name: "Reason" })).toHaveValue("not needed");
    expect(within(form).getByRole("radio", { name: "won't fix" })).toBeChecked();
  });
});

describe("creating an item", () => {
  beforeEach(() => window.history.replaceState(null, "", "/new"));

  async function fill(title: string) {
    if (title) await userEvent.type(screen.getByRole("textbox", { name: "Title" }), title);
    await userEvent.type(screen.getByRole("textbox", { name: "Body" }), "the details");
    await userEvent.type(
      screen.getByRole("textbox", { name: "Repositories" }),
      "autobutler-org/factory, autobutler-org/quark"
    );
    await userEvent.click(screen.getByRole("radio", { name: "design, still being specified" }));
    await userEvent.clear(screen.getByRole("spinbutton", { name: "Priority" }));
    await userEvent.type(screen.getByRole("spinbutton", { name: "Priority" }), "3");
  }

  const created = { item: { ...failedItem.item, state: "design" }, created: true };

  test("is pending while the server answers, then opens the new item", async () => {
    let answer: (v: unknown) => void = () => {};
    const fetch = mockAPI({ "/work": new Promise((resolve) => (answer = resolve)) });
    renderWithAPI(<NewWorkItem />);
    expect(screen.getByRole("heading", { level: 1, name: "New work item" })).toBeInTheDocument();
    await fill("rotate the staging certificates");
    await userEvent.click(screen.getByRole("button", { name: "Create" }));

    const button = screen.getByRole("button", { name: "Creating…" });
    expect(button).toHaveAttribute("aria-disabled", "true");
    await userEvent.click(button);
    const sent = posts(fetch, "/work");
    expect(sent).toHaveLength(1);
    expect(sent[0].body).toEqual({
      title: "rotate the staging certificates",
      body: "the details",
      repos: ["autobutler-org/factory", "autobutler-org/quark"],
      state: "design",
      priority: 3,
    });
    expect(sent[0].headers["Idempotency-Key"]).toMatch(/^[0-9a-f-]{36}$/);

    answer(created);
    await waitFor(() => expect(window.location.pathname).toBe(ITEM));
  });

  test("asks for a title before sending", async () => {
    const fetch = mockAPI({});
    renderWithAPI(<NewWorkItem />);
    await fill("");
    await userEvent.click(screen.getByRole("button", { name: "Create" }));
    expect(screen.getByRole("alert")).toHaveTextContent("Enter a title.");
    const title = screen.getByRole("textbox", { name: "Title" });
    expect(title).toHaveAttribute("aria-invalid", "true");
    expect(title).toHaveFocus();
    expect(posts(fetch, "/work")).toEqual([]);
  });

  test("shows the server's reason for an invalid item and keeps what was entered", async () => {
    mockAPI({
      "/work": new Reply(422, {
        error: { code: "invalid_request", message: "invalid input: blocked_by: not found" },
      }),
    });
    renderWithAPI(<NewWorkItem />);
    await fill("rotate the staging certificates");
    await userEvent.click(screen.getByRole("button", { name: "Create" }));
    expect(await screen.findByRole("alert")).toHaveTextContent(
      "invalid input: blocked_by: not found."
    );
    expect(screen.getByRole("textbox", { name: "Title" })).toHaveValue(
      "rotate the staging certificates"
    );
    expect(window.location.pathname).toBe("/new");
  });

  test("a refused token hands back to the token prompt", async () => {
    mockAPI({ "/work": unauthorized });
    const refused = vi.fn();
    renderWithAPI(<NewWorkItem />, refused);
    await fill("rotate the staging certificates");
    await userEvent.click(screen.getByRole("button", { name: "Create" }));
    await waitFor(() => expect(refused).toHaveBeenCalled());
  });

  test("after a failure to reach the server, sending again reuses the key, so no duplicate", async () => {
    const routes: Record<string, unknown> = { "/work": offline() };
    const fetch = mockAPI(routes);
    renderWithAPI(<NewWorkItem />);
    await fill("rotate the staging certificates");
    await userEvent.click(screen.getByRole("button", { name: "Create" }));
    expect(await screen.findByRole("alert")).toHaveTextContent("Could not reach the server.");
    expect(screen.getByRole("textbox", { name: "Title" })).toHaveValue(
      "rotate the staging certificates"
    );

    routes["/work"] = { ...created, created: false };
    await userEvent.click(screen.getByRole("button", { name: "Create" }));
    await waitFor(() => expect(window.location.pathname).toBe(ITEM));
    const [first, second] = posts(fetch, "/work");
    expect(second.headers["Idempotency-Key"]).toBe(first.headers["Idempotency-Key"]);
  });
});
