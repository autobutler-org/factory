import { useRef, useState, type FormEvent } from "react";
import type { DoraMetrics, DoraReport, Quantiles } from "./api";
import { duration, label, Status, Time } from "./format";
import { Link, useTitle } from "./nav";
import { usePoll } from "./poll";

const WINDOWS = [
  { days: 7, text: "Last 7 days" },
  { days: 30, text: "Last 30 days" },
  { days: 90, text: "Last 90 days" },
] as const;

const GROUP_OPTIONS = [
  { value: "", text: "None" },
  { value: "week", text: "Week" },
  { value: "claimant_kind", text: "Claimant kind" },
  { value: "source", text: "Source" },
] as const;

const SEGMENT_ORDER = ["design", "queue", "build", "review", "release"] as const;

function formatRate(perDay: number): string {
  return `${Number(perDay.toFixed(2))} / day`;
}

function formatPercent(ratio: number): string {
  return `${Number((ratio * 100).toFixed(1))}%`;
}

function countWord(n: number, singular: string, plural: string): string {
  return `${n} ${n === 1 ? singular : plural}`;
}

export function Delivery() {
  useTitle("Delivery");
  const [filter, setFilter] = useState({ repo: "", days: 30, groupBy: "" });
  const repoField = useRef<HTMLInputElement>(null);

  const apply = (e: FormEvent<HTMLFormElement>) => {
    e.preventDefault();
    const form = new FormData(e.currentTarget);
    const days = Number(form.get("days") ?? 30);
    const repo = String(form.get("repo") ?? "").trim();
    setFilter({
      repo,
      days: Number.isFinite(days) && days > 0 ? days : 30,
      groupBy: String(form.get("group_by") ?? "").trim(),
    });
    if (!repo) repoField.current?.focus();
  };

  return (
    <>
      <h1 tabIndex={-1}>Delivery</h1>
      <form className="filters" onSubmit={apply} aria-label="Filter delivery metrics">
        <label>
          Repository{" "}
          <input
            ref={repoField}
            name="repo"
            placeholder="owner/name"
            defaultValue={filter.repo}
            spellCheck={false}
          />
        </label>
        <label>
          Window{" "}
          <select name="days" defaultValue={String(filter.days)}>
            {WINDOWS.map((w) => (
              <option key={w.days} value={w.days}>
                {w.text}
              </option>
            ))}
          </select>
        </label>
        <label>
          Group by{" "}
          <select name="group_by" defaultValue={filter.groupBy}>
            {GROUP_OPTIONS.map((g) => (
              <option key={g.value} value={g.value}>
                {g.text}
              </option>
            ))}
          </select>
        </label>
        <button type="submit">Apply</button>
      </form>
      {!filter.repo ? (
        <p className="empty">
          Enter a repository (<code>owner/name</code>) to view its delivery metrics.
        </p>
      ) : (
        <DeliveryReport repo={filter.repo} days={filter.days} groupBy={filter.groupBy} />
      )}
    </>
  );
}

function DeliveryReport({ repo, days, groupBy }: { repo: string; days: number; groupBy: string }) {
  const key = `dora:${repo}:${days}:${groupBy}`;
  const poll = usePoll(key, (get, signal) => {
    const to = new Date();
    const from = new Date(to.getTime() - days * 86_400_000);
    const q = new URLSearchParams({
      repo,
      from: from.toISOString(),
      to: to.toISOString(),
    });
    if (groupBy) q.set("group_by", groupBy);
    return get<DoraReport>(`/metrics/dora?${q}`, signal);
  });
  const { data } = poll;

  return (
    <>
      <Status error={poll.error} updated={poll.updated} paused={poll.paused} />
      {data ? <ReportView report={data} /> : null}
    </>
  );
}

function ReportView({ report }: { report: DoraReport }) {
  const { total } = report;
  return (
    <>
      <p className="meta">
        <code>{report.repo}</code> · <Time at={report.from} /> to <Time at={report.to} />
      </p>

      {report.missing.length > 0 ? (
        <section className="notice" aria-label="Missing signals">
          {report.missing.length === 1 ? (
            <p>{report.missing[0]}</p>
          ) : (
            <ul>
              {report.missing.map((msg) => (
                <li key={msg}>{msg}</li>
              ))}
            </ul>
          )}
        </section>
      ) : null}

      <section aria-labelledby="dora-summary">
        <h2 id="dora-summary">Summary</h2>
        <ul className="cards">
          <li className="card">
            <h3>Deployment frequency</h3>
            <MetricValue
              value={
                total.deployment_frequency !== null ? formatRate(total.deployment_frequency) : null
              }
            />
            {total.deployment_frequency !== null ? (
              <p className="meta number">
                {countWord(total.deployments, "deployment", "deployments")}
              </p>
            ) : null}
          </li>

          <li className="card">
            <h3>Lead time</h3>
            <MetricValue value={total.lead_time ? duration(total.lead_time.median) : null} />
            <p className="meta number">
              {total.lead_time
                ? `p90 ${duration(total.lead_time.p90)} · ${countWord(total.lead_time.count, "change", "changes")} · to ${label(total.lead_time_end)}`
                : `to ${label(total.lead_time_end)}`}
            </p>
          </li>

          <li className="card">
            <h3>Change failure rate</h3>
            <MetricValue
              value={
                total.change_failure_rate !== null ? formatPercent(total.change_failure_rate) : null
              }
            />
          </li>

          <li className="card">
            <h3>Recovery time</h3>
            <MetricValue
              value={total.recovery_time ? duration(total.recovery_time.median) : null}
            />
            {total.recovery_time || total.open_failures > 0 ? (
              <p className="meta number">
                {total.recovery_time
                  ? `p90 ${duration(total.recovery_time.p90)} · ${total.recovery_time.count} resolved · ${total.open_failures} open`
                  : `${total.open_failures} open`}
              </p>
            ) : null}
          </li>

          <li className="card">
            <h3>Flow time</h3>
            <MetricValue value={total.flow ? duration(total.flow.median) : null} />
            {total.flow ? (
              <p className="meta number">
                p90 {duration(total.flow.p90)} · {countWord(total.flow.count, "change", "changes")}{" "}
                · ready to {label(total.lead_time_end)}
              </p>
            ) : null}
          </li>

          <li className="card">
            <h3>Rework rate</h3>
            <MetricValue
              value={total.rework_rate !== null ? formatPercent(total.rework_rate) : null}
            />
          </li>
        </ul>
      </section>

      <section aria-labelledby="dora-segments">
        <h2 id="dora-segments">Lead-time segments</h2>
        <ul className="segments">
          {SEGMENT_ORDER.map((name) => (
            <SegmentCard key={name} name={name} quantiles={total.segments[name] ?? null} />
          ))}
        </ul>
      </section>

      {report.group_by ? (
        <section aria-labelledby="dora-groups">
          <h2 id="dora-groups">By {label(report.group_by)}</h2>
          {report.groups.length === 0 ? (
            <p className="empty">
              No items or deployments in this window to group. Try a wider window.
            </p>
          ) : (
            <ul className="cards">
              {report.groups.map((g) => (
                <GroupCard key={g.group ?? ""} metrics={g} />
              ))}
            </ul>
          )}
        </section>
      ) : null}

      {total.items.length > 0 ? (
        <section aria-labelledby="dora-items">
          <h2 id="dora-items">
            Work items <span className="count">{total.items.length}</span>
          </h2>
          <ul className="item-links">
            {total.items.map((id) => (
              <li key={id}>
                <Link to={`/work/${encodeURIComponent(id)}`}>
                  <code>{id}</code>
                </Link>
              </li>
            ))}
          </ul>
        </section>
      ) : null}
    </>
  );
}

function MetricValue({ value }: { value: string | null }) {
  if (value === null) {
    return <p className="metric-value metric-unavailable">Unavailable</p>;
  }
  return <p className="metric-value">{value}</p>;
}

function SegmentCard({ name, quantiles }: { name: string; quantiles: Quantiles | null }) {
  return (
    <li className="card">
      <h3 className="segment-name">{name}</h3>
      {quantiles ? (
        <dl className="number">
          <dt>Median</dt>
          <dd>{duration(quantiles.median)}</dd>
          <dt>p90</dt>
          <dd>{duration(quantiles.p90)}</dd>
          <dt>Count</dt>
          <dd>{quantiles.count}</dd>
        </dl>
      ) : (
        <p className="empty">Unavailable</p>
      )}
    </li>
  );
}

function GroupCard({ metrics }: { metrics: DoraMetrics }) {
  return (
    <li className="card">
      <h3>{label(metrics.group ?? "")}</h3>
      <dl className="number">
        <dt>Deployments</dt>
        <dd>
          {metrics.deployment_frequency !== null
            ? `${formatRate(metrics.deployment_frequency)} (${metrics.deployments})`
            : "Unavailable"}
        </dd>
        <dt>Lead time</dt>
        <dd>
          {metrics.lead_time
            ? `${duration(metrics.lead_time.median)} · p90 ${duration(metrics.lead_time.p90)} (${metrics.lead_time.count})`
            : "Unavailable"}
        </dd>
        <dt>Change failure</dt>
        <dd>
          {metrics.change_failure_rate !== null
            ? formatPercent(metrics.change_failure_rate)
            : "Unavailable"}
        </dd>
        <dt>Recovery</dt>
        <dd>
          {metrics.recovery_time
            ? `${duration(metrics.recovery_time.median)} · p90 ${duration(metrics.recovery_time.p90)}`
            : metrics.open_failures > 0
              ? `Unavailable (${metrics.open_failures} open)`
              : "Unavailable"}
        </dd>
        <dt>Flow</dt>
        <dd>
          {metrics.flow
            ? `${duration(metrics.flow.median)} · p90 ${duration(metrics.flow.p90)}`
            : "Unavailable"}
        </dd>
        <dt>Rework</dt>
        <dd>{metrics.rework_rate !== null ? formatPercent(metrics.rework_rate) : "Unavailable"}</dd>
      </dl>
    </li>
  );
}
