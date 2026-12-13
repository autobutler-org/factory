import { render, screen } from "@testing-library/react";
import { duration, State, stateRole, timeRemaining } from "./format";

test.each([
  // Work items
  ["design", "neutral"],
  ["ready", "neutral"],
  ["in_progress", "progress"],
  ["in_review", "progress"],
  ["blocked", "warning"],
  ["failed", "danger"],
  ["completed", "success"],
  ["wont_fix", "neutral"],
  // Steps
  ["pending", "neutral"],
  ["running", "progress"],
  ["succeeded", "success"],
  ["skipped", "neutral"],
  ["canceled", "neutral"],
  // Outputs
  ["open", "progress"],
  ["merged", "success"],
  ["closed", "neutral"],
  // Workers
  ["active", "success"],
  ["draining", "warning"],
  ["gone", "danger"],
  // Deliveries
  ["applied", "success"],
  ["ignored", "neutral"],
  ["rejected", "danger"],
  ["error", "danger"],
  ["processing", "progress"],
  // Previews
  ["starting", "progress"],
  ["stopped", "neutral"],
  // A state this UI does not know yet
  ["something_new", "neutral"],
])("%s is %s", (state, role) => {
  expect(stateRole(state)).toBe(role);
});

test.each([
  [0, "0s"],
  [-3, "0s"],
  [0.25, "<1s"],
  [1, "1s"],
  [45, "45s"],
  [59.6, "1m"],
  [720, "12m"],
  [3599, "1h"],
  [3600, "1h"],
  [12600, "3.5h"],
  [86400, "1d"],
  [181440, "2.1d"],
])("duration(%s) is %s", (seconds, want) => {
  expect(duration(seconds)).toBe(want);
});

test("a state is written out, not only colored", () => {
  render(<State state="in_progress" />);
  expect(screen.getByText("in progress")).toBeInTheDocument();
});

test("timeRemaining formats remaining preview duration and expired timestamps", () => {
  const now = Date.parse("2026-11-20T12:00:00Z");
  expect(timeRemaining("2026-11-20T15:30:00Z", now)).toBe("3.5h left");
  expect(timeRemaining("2026-11-20T12:12:00Z", now)).toBe("12m left");
  expect(timeRemaining("2026-11-20T11:59:00Z", now)).toBe("expired");
  expect(timeRemaining("not-a-date", now)).toBe("expired");
});
