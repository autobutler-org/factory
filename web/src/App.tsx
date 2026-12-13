import { useCallback, useEffect, useMemo, useRef, useState, type FormEvent } from "react";
import { NewWorkItem } from "./Actions";
import { Adapters } from "./Adapters";
import { ApiError, getter, poster, signOut, whoAmI, type Me } from "./api";
import { Board } from "./Board";
import { Delivery } from "./Delivery";
import { SandboxPage } from "./Logs";
import { Link, usePath, useTitle } from "./nav";
import { ApiContext } from "./poll";
import { StepOutputPage } from "./StepOutput";
import { WorkItemPage } from "./WorkItem";
import { Workers } from "./Workers";

// An API token lives in sessionStorage: it survives a reload, not the tab. A sign-in session lives
// in an HttpOnly cookie the page never sees.
const TOKEN_KEY = "factory.apiToken";

function readToken(): string {
  try {
    return sessionStorage.getItem(TOKEN_KEY) ?? "";
  } catch {
    return "";
  }
}

function writeToken(token: string) {
  try {
    if (token) sessionStorage.setItem(TOKEN_KEY, token);
    else sessionStorage.removeItem(TOKEN_KEY);
  } catch {
    // Storage blocked: the token lasts until reload.
  }
}

// Why the person is signed out, for the sign-in page to say.
type Reason = "refused" | "ended" | "signedOut" | undefined;

type Auth =
  | { kind: "checking"; reason?: Reason }
  | { kind: "token"; token: string }
  | { kind: "session"; me: Me }
  | { kind: "signedOut"; signInURL?: string; reason?: Reason; error?: string };

export function App() {
  const [auth, setAuth] = useState<Auth>(() => {
    const token = readToken();
    return token ? { kind: "token", token } : { kind: "checking" };
  });
  const [paused, setPaused] = useState(false);
  const [signOutError, setSignOutError] = useState("");

  // Without a token, ask whether the browser has a sign-in session.
  useEffect(() => {
    if (auth.kind !== "checking") return;
    let live = true;
    const reason = auth.reason;
    whoAmI().then(
      (r) => {
        if (!live) return;
        setAuth(
          "me" in r
            ? { kind: "session", me: r.me }
            : { kind: "signedOut", signInURL: r.signInURL, reason }
        );
      },
      (err: unknown) => {
        if (!live) return;
        // A 404 is a server older than sign-in: it only takes tokens.
        const error =
          err instanceof ApiError && err.status === 404
            ? undefined
            : `Could not check sign-in: ${err instanceof Error ? err.message : String(err)}. Reload the page, or enter an API token.`;
        setAuth({ kind: "signedOut", reason, error });
      }
    );
    return () => {
      live = false;
    };
  }, [auth]);

  const save = (t: string) => {
    writeToken(t);
    setAuth(t ? { kind: "token", token: t } : { kind: "checking" });
  };
  const refused = useCallback(() => {
    writeToken("");
    setAuth((a) => ({ kind: "checking", reason: a.kind === "session" ? "ended" : "refused" }));
  }, []);
  const token = auth.kind === "token" ? auth.token : "";
  const csrf = auth.kind === "session" ? (auth.me.csrf_token ?? "") : "";
  const api = useMemo(
    () => ({ get: getter(token), post: poster(token, csrf), refused, paused }),
    [token, csrf, refused, paused]
  );
  const signedIn = auth.kind === "token" || auth.kind === "session";

  const end = async (me: Me) => {
    try {
      await signOut(me);
      setSignOutError("");
      setAuth({ kind: "checking", reason: "signedOut" });
    } catch (err) {
      const message = err instanceof Error ? err.message : String(err);
      setSignOutError(`Sign-out failed: ${message}. Reload the page and try again.`);
    }
  };

  return (
    <>
      <header>
        {signedIn ? (
          <nav aria-label="Main">
            <span className="brand">factory</span>
            <Link to="/">Board</Link>
            <Link to="/workers">Workers</Link>
            <Link to="/adapters">Adapters</Link>
            <Link to="/delivery">Delivery</Link>
            <Link to="/new">New work item</Link>
            <span className="actions">
              <button type="button" aria-pressed={paused} onClick={() => setPaused(!paused)}>
                Pause updates
              </button>
              {auth.kind === "session" ? (
                <>
                  <span className="who">
                    {auth.me.via === "local"
                      ? "Local access, no sign-in"
                      : `Signed in as ${auth.me.name}`}
                  </span>
                  {auth.me.via === "session" ? (
                    <button type="button" className="link" onClick={() => void end(auth.me)}>
                      Sign out
                    </button>
                  ) : null}
                </>
              ) : (
                <button type="button" className="link" onClick={() => save("")}>
                  Forget token
                </button>
              )}
            </span>
          </nav>
        ) : (
          <div className="bar">
            <span className="brand">factory</span>
          </div>
        )}
      </header>
      <main>
        {signOutError && auth.kind === "session" ? (
          <p role="alert" className="error">
            {signOutError}
          </p>
        ) : null}
        {signedIn ? (
          <ApiContext.Provider value={api}>
            <Page />
          </ApiContext.Provider>
        ) : auth.kind === "checking" ? (
          <p className="status" role="status">
            Checking sign-in…
          </p>
        ) : auth.signInURL ? (
          <SignIn url={auth.signInURL} reason={auth.reason} error={auth.error} onSave={save} />
        ) : (
          <TokenForm refused={auth.reason === "refused"} error={auth.error} onSave={save} />
        )}
      </main>
    </>
  );
}

function Page() {
  const path = usePath();
  // After a client-side navigation, focus the new page's heading so keyboard and screen-reader
  // users start there, as they would after a full load. The first render keeps the browser's focus.
  const first = useRef(true);
  useEffect(() => {
    if (first.current) {
      first.current = false;
      return;
    }
    document.querySelector<HTMLElement>("main h1")?.focus();
  }, [path]);
  const log = /^\/work\/([^/]+)\/sandboxes\/([^/]+)\/?$/.exec(path);
  if (log) {
    const [id, name] = [decodeURIComponent(log[1]), decodeURIComponent(log[2])];
    return <SandboxPage key={path} id={id} name={name} />;
  }
  const output = /^\/work\/([^/]+)\/steps\/([^/]+)\/output\/?$/.exec(path);
  if (output) {
    const [id, step] = [decodeURIComponent(output[1]), decodeURIComponent(output[2])];
    return <StepOutputPage key={path} id={id} stepID={step} />;
  }
  const work = /^\/work\/([^/]+)\/?$/.exec(path);
  if (work) return <WorkItemPage key={work[1]} id={decodeURIComponent(work[1])} />;
  if (path === "/workers" || path === "/workers/") return <Workers />;
  if (path === "/adapters" || path === "/adapters/") return <Adapters />;
  if (path === "/delivery" || path === "/delivery/") return <Delivery />;
  if (path === "/new" || path === "/new/") return <NewWorkItem />;
  if (path === "/") return <Board />;
  return <NotFound path={path} />;
}

function NotFound({ path }: { path: string }) {
  useTitle("Not found");
  return (
    <>
      <h1 tabIndex={-1}>Not found</h1>
      <p>
        No page at <code>{path}</code>. <Link to="/">Go to the board</Link>.
      </p>
    </>
  );
}

const signedOutText: Record<Exclude<Reason, undefined>, string> = {
  refused: "The server refused that token. Sign in, or enter a current API token.",
  ended: "Your sign-in session ended. Sign in again.",
  signedOut: "You signed out.",
};

// SignIn is the signed-out page of a server with sign-in: a link to the identity provider that
// comes back to this page, and an API token as the other way in.
function SignIn({
  url,
  reason,
  error,
  onSave,
}: {
  url: string;
  reason: Reason;
  error?: string;
  onSave: (token: string) => void;
}) {
  useTitle("Sign in");
  const back = window.location.pathname + window.location.search;
  const message = error ?? (reason ? signedOutText[reason] : undefined);
  return (
    <div className="sign-in">
      <h1 tabIndex={-1}>Sign in</h1>
      {message ? (
        <p
          role={reason === "signedOut" && !error ? "status" : "alert"}
          className={reason === "signedOut" && !error ? undefined : "error"}
        >
          {message}
        </p>
      ) : null}
      <p>
        <a className="button" href={`${url}?return_to=${encodeURIComponent(back)}`}>
          Sign in with your organization&apos;s account
        </a>
      </p>
      <h2>Or use an API token</h2>
      <TokenFields
        help="An admin creates one with 'factory tokens create'. It is kept for this tab only."
        refused={false}
        onSave={onSave}
      />
    </div>
  );
}

function TokenForm({
  refused,
  error,
  onSave,
}: {
  refused: boolean;
  error?: string;
  onSave: (token: string) => void;
}) {
  useTitle("API token");
  return (
    <>
      <h1 tabIndex={-1}>API token</h1>
      <TokenFields
        help={
          error ??
          (refused
            ? "The server refused that token. Enter the current FACTORY_API_TOKEN."
            : "Enter the server's FACTORY_API_TOKEN. It is kept for this tab only.")
        }
        refused={refused || error !== undefined}
        autoFocus
        onSave={onSave}
      />
    </>
  );
}

function TokenFields({
  help,
  refused,
  autoFocus = false,
  onSave,
}: {
  help: string;
  refused: boolean;
  autoFocus?: boolean;
  onSave: (token: string) => void;
}) {
  const submit = (e: FormEvent<HTMLFormElement>) => {
    e.preventDefault();
    const t = String(new FormData(e.currentTarget).get("token") ?? "").trim();
    if (t) onSave(t);
  };
  return (
    <form className="token" onSubmit={submit}>
      <p
        id="token-help"
        role={refused ? "alert" : undefined}
        className={refused ? "error" : undefined}
      >
        {help}
      </p>
      <label>
        Token{" "}
        <input
          name="token"
          type="password"
          autoComplete="off"
          required
          autoFocus={autoFocus}
          spellCheck={false}
          aria-describedby="token-help"
          aria-invalid={refused || undefined}
        />
      </label>
      <button type="submit">Continue</button>
    </form>
  );
}
