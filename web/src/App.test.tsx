import { render, screen } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { STATES } from "./api";
import { App } from "./App";
import { itemRoutes, ITEM_ID } from "./fixtures";
import { mockAPI, Reply } from "./testing";

const emptyBoard = Object.fromEntries(
  STATES.map((s) => [`/work?state=${s}&limit=200`, { items: [], next_cursor: "" }])
);
const unauthorized = new Reply(401, {
  error: { code: "unauthorized", message: "send the API token" },
});
// A server with sign-in adds where to sign in to every 401.
const signInFirst = new Reply(401, {
  error: { code: "unauthorized", message: "sign in", sign_in_url: "/auth/login" },
});
const alice = {
  name: "alice@example.com",
  scopes: ["work:read"],
  via: "session",
  csrf_token: "csrf-1",
  sign_out_url: "/auth/logout",
};

beforeEach(() => window.history.replaceState(null, "", "/"));

test("asks for the token once, keeps it for the tab, and sends it", async () => {
  const fetch = mockAPI({ ...emptyBoard, "/me": unauthorized });
  render(<App />);

  expect(await screen.findByRole("heading", { name: "API token" })).toBeInTheDocument();
  expect(fetch).toHaveBeenCalledTimes(1);
  await userEvent.type(screen.getByLabelText("Token"), "s3cret");
  await userEvent.click(screen.getByRole("button", { name: "Continue" }));

  expect(await screen.findByRole("heading", { name: "Board" })).toBeInTheDocument();
  expect(sessionStorage.getItem("factory.apiToken")).toBe("s3cret");
  expect(localStorage.length).toBe(0);
  expect(fetch.mock.calls[1][1]?.headers).toEqual({ Authorization: "Bearer s3cret" });
  // The token is never on the page.
  expect(document.body.textContent).not.toContain("s3cret");
});

test("a stored token skips the prompt", async () => {
  sessionStorage.setItem("factory.apiToken", "s3cret");
  mockAPI(emptyBoard);
  render(<App />);
  expect(await screen.findByRole("heading", { name: "Board" })).toBeInTheDocument();
  expect(screen.queryByLabelText("Token")).not.toBeInTheDocument();
});

test("a refused token asks again with a clear message", async () => {
  sessionStorage.setItem("factory.apiToken", "stale");
  const routes: Record<string, unknown> = Object.fromEntries(
    [...Object.keys(emptyBoard), "/me"].map((k) => [k, unauthorized])
  );
  mockAPI(routes);
  render(<App />);

  expect(await screen.findByRole("alert")).toHaveTextContent(
    "The server refused that token. Enter the current FACTORY_API_TOKEN."
  );
  const field = screen.getByLabelText("Token");
  expect(field).toHaveAttribute("aria-invalid", "true");
  expect(field).toHaveAccessibleDescription(
    "The server refused that token. Enter the current FACTORY_API_TOKEN."
  );
  expect(sessionStorage.getItem("factory.apiToken")).toBeNull();

  // The right token gets the board.
  Object.assign(routes, emptyBoard);
  await userEvent.type(screen.getByLabelText("Token"), "fresh");
  await userEvent.click(screen.getByRole("button", { name: "Continue" }));
  expect(await screen.findByRole("heading", { name: "Board" })).toBeInTheDocument();
});

test("links move between pages without reloading", async () => {
  sessionStorage.setItem("factory.apiToken", "s3cret");
  mockAPI({
    ...emptyBoard,
    [`/work?state=failed&limit=200`]: {
      items: [
        { id: ITEM_ID, title: "build the factory web UI", repos: [], stage: "", priority: 0 },
      ],
      next_cursor: "",
    },
    ...itemRoutes(),
    "/workers": { workers: [] },
  });
  render(<App />);

  await userEvent.click(await screen.findByRole("link", { name: "build the factory web UI" }));
  expect(window.location.pathname).toBe(`/work/${ITEM_ID}`);
  expect(await screen.findByRole("region", { name: "Timeline" })).toBeInTheDocument();

  await userEvent.click(screen.getByRole("link", { name: "Workers" }));
  expect(await screen.findByText(/^No worker has registered\./)).toBeInTheDocument();
  expect(screen.getByRole("link", { name: "Workers" })).toHaveAttribute("aria-current", "page");
});

test("a navigation titles the page and moves focus to its heading", async () => {
  sessionStorage.setItem("factory.apiToken", "s3cret");
  mockAPI({
    ...emptyBoard,
    "/workers": { workers: [] },
    "/adapters/deliveries": { adapters: ["api"], deliveries: [] },
  });
  render(<App />);
  expect(await screen.findByRole("heading", { name: "Board" })).toBeInTheDocument();
  expect(document.title).toBe("Board · factory");

  await userEvent.click(screen.getByRole("link", { name: "Workers" }));
  const heading = await screen.findByRole("heading", { level: 1, name: "Workers" });
  expect(heading).toHaveFocus();
  expect(document.title).toBe("Workers · factory");

  await userEvent.click(screen.getByRole("link", { name: "Adapters" }));
  expect(window.location.pathname).toBe("/adapters");
  expect(await screen.findByRole("heading", { level: 1, name: "Adapters" })).toHaveFocus();
  expect(document.title).toBe("Adapters · factory");
  expect(screen.getByRole("link", { name: "Adapters" })).toHaveAttribute("aria-current", "page");

  await userEvent.click(screen.getByRole("link", { name: "Delivery" }));
  expect(window.location.pathname).toBe("/delivery");
  expect(await screen.findByRole("heading", { level: 1, name: "Delivery" })).toHaveFocus();
  expect(document.title).toBe("Delivery · factory");
  expect(screen.getByRole("link", { name: "Delivery" })).toHaveAttribute("aria-current", "page");

  await userEvent.click(screen.getByRole("link", { name: "New work item" }));
  expect(window.location.pathname).toBe("/new");
  expect(await screen.findByRole("heading", { level: 1, name: "New work item" })).toHaveFocus();
  expect(document.title).toBe("New work item · factory");
});

test("the token prompt describes the field, and marks it invalid once refused", async () => {
  mockAPI({ "/me": unauthorized });
  render(<App />);
  const field = await screen.findByLabelText("Token");
  expect(field).toHaveAccessibleDescription(
    "Enter the server's FACTORY_API_TOKEN. It is kept for this tab only."
  );
  expect(field).not.toHaveAttribute("aria-invalid");
  expect(document.title).toBe("API token · factory");
});

test("updates can be paused from the header", async () => {
  sessionStorage.setItem("factory.apiToken", "s3cret");
  mockAPI(emptyBoard);
  render(<App />);
  await screen.findByText(/^Updated /);
  const pause = screen.getByRole("button", { name: "Pause updates" });
  expect(pause).toHaveAttribute("aria-pressed", "false");

  await userEvent.click(pause);
  expect(pause).toHaveAttribute("aria-pressed", "true");
  expect(screen.getByText(/^Updates paused\. Showing data from /)).toBeInTheDocument();
});

test("a sign-in session gets the board without a token, and shows who is signed in", async () => {
  const fetch = mockAPI({ ...emptyBoard, "/me": alice });
  render(<App />);
  expect(await screen.findByRole("heading", { name: "Board" })).toBeInTheDocument();
  expect(screen.getByText("Signed in as alice@example.com")).toBeInTheDocument();
  expect(screen.queryByRole("button", { name: "Forget token" })).not.toBeInTheDocument();
  // The session's cookie does the work: no Authorization header.
  expect(fetch.mock.calls[1][1]?.headers).toEqual({});
});

test("signed out on a server with sign-in, it links to sign-in and back here", async () => {
  window.history.replaceState(null, "", "/work/abc?x=1");
  mockAPI({ "/me": signInFirst });
  render(<App />);
  expect(await screen.findByRole("heading", { level: 1, name: "Sign in" })).toBeInTheDocument();
  expect(document.title).toBe("Sign in · factory");
  expect(
    screen.getByRole("link", { name: "Sign in with your organization's account" })
  ).toHaveAttribute("href", "/auth/login?return_to=%2Fwork%2Fabc%3Fx%3D1");
  // An API token is the other way in.
  expect(
    screen.getByRole("heading", { level: 2, name: "Or use an API token" })
  ).toBeInTheDocument();
  expect(screen.getByLabelText("Token")).toHaveAccessibleDescription(
    "An admin creates one with 'factory tokens create'. It is kept for this tab only."
  );
  expect(screen.queryByRole("alert")).not.toBeInTheDocument();
});

test("an ended session sends the person to sign in again", async () => {
  const routes: Record<string, unknown> = { ...emptyBoard, "/me": alice };
  mockAPI(routes);
  render(<App />);
  expect(await screen.findByRole("heading", { name: "Board" })).toBeInTheDocument();

  for (const k of Object.keys(emptyBoard)) routes[k] = signInFirst;
  routes["/me"] = signInFirst;
  await userEvent.click(screen.getByRole("button", { name: "Pause updates" }));
  await userEvent.click(screen.getByRole("button", { name: "Pause updates" }));

  expect(await screen.findByRole("alert")).toHaveTextContent(
    "Your sign-in session ended. Sign in again."
  );
  expect(
    screen.getByRole("link", { name: "Sign in with your organization's account" })
  ).toBeInTheDocument();
});

test("sign out sends the CSRF token, then shows the sign-in page", async () => {
  const routes: Record<string, unknown> = { ...emptyBoard, "/me": alice, "/auth/logout": {} };
  const fetch = mockAPI(routes);
  render(<App />);
  await screen.findByRole("heading", { name: "Board" });

  routes["/me"] = signInFirst;
  await userEvent.click(screen.getByRole("button", { name: "Sign out" }));
  // "Checking sign-in…" is a status too, so wait for the message itself.
  expect(await screen.findByText("You signed out.")).toHaveAttribute("role", "status");
  const logout = fetch.mock.calls.find(([url]) => String(url) === "/auth/logout");
  expect(logout?.[1]).toMatchObject({ method: "POST", headers: { "X-CSRF-Token": "csrf-1" } });
  expect(screen.getByRole("heading", { level: 1, name: "Sign in" })).toBeInTheDocument();
});

test("a failed sign-out says so and how to recover", async () => {
  mockAPI({
    ...emptyBoard,
    "/me": alice,
    "/auth/logout": new Reply(403, { error: { code: "csrf_failed", message: "no CSRF token" } }),
  });
  render(<App />);
  await screen.findByRole("heading", { name: "Board" });
  await userEvent.click(screen.getByRole("button", { name: "Sign out" }));
  expect(await screen.findByRole("alert")).toHaveTextContent(
    "Sign-out failed: no CSRF token. Reload the page and try again."
  );
  // Still signed in: the session was not ended.
  expect(screen.getByText("Signed in as alice@example.com")).toBeInTheDocument();
});

test("a loopback server without a shared token needs no sign-in, and says so", async () => {
  mockAPI({ ...emptyBoard, "/me": { name: "local", scopes: ["admin"], via: "local" } });
  render(<App />);
  expect(await screen.findByRole("heading", { name: "Board" })).toBeInTheDocument();
  expect(screen.getByText("Local access, no sign-in")).toBeInTheDocument();
  expect(screen.queryByRole("button", { name: "Sign out" })).not.toBeInTheDocument();
});

test("while it checks for a session it says so, and a failed check offers the token", async () => {
  mockAPI({
    "/me": new Reply(500, { error: { code: "internal", message: "internal error" } }),
  });
  render(<App />);
  expect(screen.getByRole("status")).toHaveTextContent("Checking sign-in…");
  expect(await screen.findByRole("alert")).toHaveTextContent(
    "Could not check sign-in: internal error. Reload the page, or enter an API token."
  );
  expect(screen.getByLabelText("Token")).toBeInTheDocument();
});

test("signed out hides navigation links and fetches only /api/v1/me", async () => {
  const fetch = mockAPI({ ...emptyBoard, "/me": signInFirst });
  render(<App />);
  expect(await screen.findByRole("heading", { level: 1, name: "Sign in" })).toBeInTheDocument();
  expect(screen.getByText("factory")).toBeInTheDocument();
  expect(screen.queryByRole("navigation")).not.toBeInTheDocument();
  for (const name of ["Board", "Workers", "Adapters", "Delivery", "New work item"]) {
    expect(screen.queryByRole("link", { name })).not.toBeInTheDocument();
  }
  expect(fetch).toHaveBeenCalledTimes(1);
  expect(String(fetch.mock.calls[0][0])).toBe("/api/v1/me");
});
