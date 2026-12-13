// The API's JSON shapes (docs/api.md), a fetch wrapper that sends the token, and sign-in.
// ponytail: hand-written until the OpenAPI document (#5) exists to generate them from.

export const STATES = [
  "design",
  "ready",
  "in_progress",
  "in_review",
  "blocked",
  "failed",
  "completed",
  "wont_fix",
] as const;

export type WorkItem = {
  id: string;
  source: string | null;
  external_id: string | null;
  external_url: string | null;
  title: string;
  body: string;
  repos: string[];
  state: string;
  stage: string;
  state_reason: string;
  priority: number;
  attempts: number;
  claimed_by: string | null;
  lease_expires_at: string | null;
  requires: string[];
  created_at: string;
  updated_at: string;
  state_changed_at: string;
};

// GET /work/{id} adds the states the item may move to now, computed by the server.
export type WorkItemDetail = WorkItem & { allowed_transitions: string[] };

export type WorkList = { items: WorkItem[]; next_cursor: string };

export type WorkEvent = {
  id: number;
  at: string;
  actor_kind: string;
  actor_id: string;
  type: string;
  from_state: string | null;
  to_state: string | null;
  payload: Record<string, unknown> | null;
};

export type Output = {
  id: number;
  repo: string;
  kind: string;
  branch: string;
  url: string;
  sha: string;
  status: string;
};

export type Step = {
  id: string;
  position: number;
  key: string;
  kind: string;
  sandbox_key: string;
  state: string;
  attempts: number;
  claimed_by: string | null;
  stage: string;
  result: unknown;
  started_at: string | null;
  finished_at: string | null;
};

// What is kept of a step's gate output (GET /steps/{id}/output), without the output.
export type StepOutput = { step_id: string; bytes: number; created_at: string };

export type Graph = {
  graph: { id: string; version: number; template: string; state: string; created_at: string };
  steps: Step[];
  edges: { step_id: string; depends_on_id: string }[];
  step_outputs: StepOutput[];
};

export type Hold = { work_item_id: string; title: string; step_id?: string; step_key?: string };

export type Worker = {
  id: string;
  name: string;
  kind: string;
  capabilities: { harnesses?: string[]; labels?: string[] };
  version: string;
  registered_at: string;
  last_seen_at: string;
  state: string;
  holds: Hold[];
};

// A worker sandbox (Kubernetes Job) the launcher ran for a work item.
export type Sandbox = {
  name: string;
  key: string;
  repo: string;
  image: string;
  phase: string;
  created: string;
};

export type LogLine = { time: string; text: string; truncated?: boolean };

// One read of a sandbox's log: GET /work/{id}/sandboxes/{name}/logs?tail= or ?after=.
export type LogRead = {
  sandbox: Sandbox;
  lines: LogLine[];
  cursor: string;
  more: boolean;
  pending: { reason: string; message: string } | null;
};

// Delivery metrics (GET /api/v1/metrics/dora, internal/dora).
export type Quantiles = {
  count: number;
  median: number;
  p90: number;
};

export type DoraMetrics = {
  group?: string;
  deployments: number;
  deployment_frequency: number | null;
  lead_time: Quantiles | null;
  lead_time_end: string;
  segments: Record<string, Quantiles | null>;
  flow: Quantiles | null;
  change_failure_rate: number | null;
  recovery_time: Quantiles | null;
  open_failures: number;
  rework_rate: number | null;
  items: string[];
};

export type DoraReport = {
  repo: string;
  from: string;
  to: string;
  group_by?: string;
  total: DoraMetrics;
  groups: DoraMetrics[];
  missing: string[];
};

// Stored inbound delivery metadata (GET /api/v1/adapters/deliveries).
export type Delivery = {
  source: string;
  delivery_id: string;
  received_at: string;
  processed_at: string | null;
  result: string;
  error: string;
  actor: string;
};

export type DeliveriesResponse = {
  adapters: string[];
  deliveries: Delivery[];
};

export type ReplayResult = {
  result: string;
  reason: string;
};

// Live preview of in-review work (GET /api/v1/work/{id}/previews).
export type Preview = {
  id: string;
  work_item_id: string;
  step_id: string;
  repo: string;
  branch: string;
  commit_sha: string;
  pod_name: string;
  port: number;
  url: string;
  state: string;
  stop_reason: string;
  created_at: string;
  ready_at: string | null;
  expires_at: string;
  stopped_at: string | null;
  first_opened_by: string;
  first_opened_at: string | null;
};

export type PreviewsResponse = {
  previews: Preview[];
};

export type StopPreviewResponse = {
  stopped: Preview[];
};

export class ApiError extends Error {
  readonly status: number;
  readonly code: string;
  constructor(status: number, code: string, message: string) {
    super(message);
    this.status = status;
    this.code = code;
  }
}

export type Get = <T>(path: string, signal?: AbortSignal) => Promise<T>;
export type Post = <T>(path: string, body: unknown, headers?: Record<string, string>) => Promise<T>;

// A refused request throws an ApiError with the server's code and message. A request that never
// reached the server (offline, connection refused) throws fetch's TypeError.
async function request(token: string, path: string, init: RequestInit = {}) {
  const resp = await fetch(`/api/v1${path}`, {
    ...init,
    headers: { ...(token ? { Authorization: `Bearer ${token}` } : {}), ...init.headers },
  });
  if (!resp.ok) throw await apiError(resp);
  return resp;
}

// Who the server says the caller is (GET /api/v1/me). A sign-in session comes with the CSRF token
// its writes carry and where to sign out.
export type Me = {
  name: string;
  scopes: string[];
  via: "session" | "token" | "shared" | "local";
  csrf_token?: string;
  sign_out_url?: string;
};

async function apiError(resp: Response): Promise<ApiError & { signInURL?: string }> {
  const body = await resp.json().catch(() => null);
  const err: ApiError & { signInURL?: string } = new ApiError(
    resp.status,
    body?.error?.code ?? "",
    body?.error?.message ?? `${resp.status} ${resp.statusText}`
  );
  if (typeof body?.error?.sign_in_url === "string") err.signInURL = body.error.sign_in_url;
  return err;
}

// getter returns a GET for /api/v1 paths. With a token it sends it as a bearer token; without one
// the browser sends the sign-in session's cookie. A JSON reply is decoded; a plain text one (a
// step's gate output) is returned as a string.
export function getter(token: string): Get {
  return async <T>(path: string, signal?: AbortSignal) => {
    const resp = await request(token, path, { signal });
    if (resp.headers.get("Content-Type")?.startsWith("text/plain")) {
      return (await resp.text()) as T;
    }
    return (await resp.json()) as T;
  };
}

// poster returns a JSON POST for /api/v1 paths that sends the token, as getter does, or with a
// sign-in session the session's CSRF token.
export function poster(token: string, csrf = ""): Post {
  return async <T>(path: string, body: unknown, headers: Record<string, string> = {}) => {
    const resp = await request(token, path, {
      method: "POST",
      headers: {
        "Content-Type": "application/json",
        ...(csrf ? { "X-CSRF-Token": csrf } : {}),
        ...headers,
      },
      body: JSON.stringify(body),
    });
    return (await resp.json()) as T;
  };
}

// whoAmI asks who the browser's session is. A 401 resolves to where to sign in, if the server
// has sign-in; any other failure is thrown.
export async function whoAmI(): Promise<{ me: Me } | { signInURL?: string }> {
  const resp = await fetch("/api/v1/me");
  if (resp.ok) return { me: (await resp.json()) as Me };
  const err = await apiError(resp);
  if (resp.status === 401) return { signInURL: err.signInURL };
  throw err;
}

// signOut ends the browser's sign-in session.
export async function signOut(me: Me): Promise<void> {
  const resp = await fetch(me.sign_out_url ?? "/auth/logout", {
    method: "POST",
    headers: { "X-CSRF-Token": me.csrf_token ?? "" },
  });
  if (!resp.ok) throw await apiError(resp);
}
