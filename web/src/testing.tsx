import { render } from "@testing-library/react";
import type { ReactNode } from "react";
import { getter, poster } from "./api";
import { ApiContext } from "./poll";

// Reply is a non-200 answer; any other route value is a 200 with that JSON.
export class Reply {
  readonly status: number;
  readonly body: unknown;
  constructor(status: number, body: unknown) {
    this.status = status;
    this.body = body;
  }
}

// Text is a 200 with a plain text body, such as a step's gate output.
export class Text {
  readonly body: string;
  constructor(body: string) {
    this.body = body;
  }
}

// mockAPI answers fetch from routes keyed by path and query (without /api/v1); anything else is a
// 404. Routes are read on every call, so a test can change one between calls. A route that is a
// promise answers when it settles, so a test can hold a request pending; one that is an Error
// makes fetch reject with it, as it does when the server cannot be reached. It returns the mock
// so a test can read the calls.
export function mockAPI(routes: Record<string, unknown>) {
  return vi.spyOn(globalThis, "fetch").mockImplementation(async (input) => {
    const url = new URL(String(input), "http://factory.test");
    const key = url.pathname.replace(/^\/api\/v1/, "") + url.search;
    const hit = await routes[key];
    if (hit instanceof Error) throw hit;
    if (hit instanceof Text) {
      return new Response(hit.body, {
        status: 200,
        headers: { "Content-Type": "text/plain; charset=utf-8" },
      });
    }
    const reply =
      hit === undefined
        ? new Reply(404, { error: { code: "not_found", message: "no " + key } })
        : hit instanceof Reply
          ? hit
          : new Reply(200, hit);
    return new Response(JSON.stringify(reply.body), {
      status: reply.status,
      headers: { "Content-Type": "application/json" },
    });
  });
}

export function renderWithAPI(ui: ReactNode, refused = () => {}) {
  return render(
    <ApiContext.Provider value={{ get: getter("t0ken"), post: poster("t0ken"), refused }}>
      {ui}
    </ApiContext.Provider>
  );
}
