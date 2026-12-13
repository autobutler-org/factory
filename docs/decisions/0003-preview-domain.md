# 0003: preview domain and cookie isolation

- Status: accepted
- Issues: [#29](https://github.com/autobutler-org/factory/issues/29)
- Affects: `internal/previewproxy`, `internal/api`, `deploy/chart`

## Decision

1. **Serve each live preview on its own subdomain under a dedicated preview domain (`<pod>.<preview-domain>`).**
   Operators should choose a separate registrable domain (different eTLD+1) from the factory UI host, such as
   `previews.example.dev` alongside `factory.example.com`, so browsers treat previews as cross-site from the factory
   UI.
2. **Authenticate each preview host with its own host-only cookie (`__Host-factory_preview`).** When an
   unauthenticated browser hits `<pod>.<preview-domain>`, the preview proxy redirects to `GET /auth/preview` on the
   factory UI origin. The factory origin checks the user's session and authorization (`work:read`, plus any source
   and repository limits), mints a single-use 60-second code stored as a SHA-256 hash in `preview_auth_codes`, and
   redirects to `<pod>.<preview-domain>/__factory_preview/callback?code=...`. The callback consumes the code, starts a
   1-hour session bound to that pod in `preview_sessions`, and sets `__Host-factory_preview` with `HttpOnly`,
   `Secure`, `Path=/`, `SameSite=Lax`, and no `Domain` attribute.
3. **Scrub factory credentials on requests and cookies on responses as defense in depth.** Even if an operator puts
   the preview domain under the same eTLD+1 as the factory UI, the reverse proxy strips `__Host-factory_*` cookies,
   `X-CSRF-Token`, spoofed `X-Factory-*` headers, and factory bearer tokens (`fat_`, `fwc_`, `fmp_`, and the shared
   token) before forwarding to the preview pod. On upstream responses, it drops any `Set-Cookie` targeting
   `__Host-factory_*` or any `Domain` other than the preview host itself, and strips `Domain=` when it matches the
   preview host so cookies stay host-only.
4. **End preview sessions immediately when the preview ends.** Stopping or failing a preview deletes every row for
   that pod from `preview_sessions` in the same transaction.

## Context

A live preview runs unreviewed, agent-authored code in a worker pod and serves HTML, JavaScript, CSS, APIs, and
WebSockets directly to a reviewer's browser. A browser viewing a preview executes arbitrary JavaScript controlled by
the pull request under review.

If previews were served under paths on the factory UI origin (for example `https://factory.example.com/previews/<pod>/`):

- Preview JavaScript would share the factory UI's origin (`Same-Origin Policy`), giving it full access to `/api/v1/*`,
  the CSRF token from `GET /api/v1/me`, and the reviewer's admin or operator session.
- Previewed applications built to run at `/` (SPAs, asset bundles, root-relative API routes) break under a path
  prefix without invasive HTML/JS rewriting.

If previews were served as subdomains of the factory UI's registrable domain (for example
`https://<pod>.preview.factory.example.com` alongside `https://factory.example.com`):

- Both origins share the same site (`example.com`). A compromised preview could attempt cookie tossing against parent
  domains (mitigated by `__Host-` prefix on factory cookies, and blocked by our `Set-Cookie` scrubber) and would be
  considered same-site for `SameSite=Lax` and `SameSite=Strict` cookie semantics.
- Using a separate registrable domain puts the browser's full site-isolation boundary between preview code and the
  factory UI, in addition to origin isolation between sibling previews (`<pod-a>.<preview-domain>` and
  `<pod-b>.<preview-domain>`).

## Alternatives considered

- **Path-based reverse proxy on the factory host (`/previews/<pod>/...`):** rejected because it collapses the
  Same-Origin Policy boundary between untrusted preview code and the factory UI, and breaks root-relative web apps.
- **Sharing a wildcard session cookie (`.previews.example.dev`) across all preview pods:** rejected because one
  preview's server or scripts could read or reuse a session authorized for a different repository or work item, and
  revoking one preview would not end sessions scoped to that pod.
- **Authenticating preview traffic directly with an OIDC redirect per pod:** rejected because identity providers
  generally refuse wildcard `redirect_uri` patterns. Routing through `GET /auth/preview` on the main factory origin
  keeps a single fixed OIDC redirect URI (`/auth/callback`) while enforcing factory's own authorization rules
  (repository/source limits and pod lookup) before minting a preview session.

## Consequences

- Operators who enable previews configure a wildcard DNS record (`*.<preview-domain>`) and a wildcard TLS certificate
  (typically DNS-01 via cert-manager) alongside the factory UI certificate.
- Every preview pod gets its own clean origin at `/`, so single-page apps, Vite/Next.js dev servers, WebSockets, and
  Server-Sent Events work without path rewriting.
- Preview sessions expire after 1 hour or immediately when the preview stops or fails, and cannot access any other
  preview pod or any factory `/api/v1` route.
