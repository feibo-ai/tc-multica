// @vitest-environment jsdom

import type { ReactNode } from "react";
import { cleanup, render, screen } from "@testing-library/react";
import { afterEach, describe, expect, it } from "vitest";
import { I18nProvider } from "@multica/core/i18n/react";
import type { RecordedUsageResponse, RecordedUsageRow } from "@multica/core/types";
import enCommon from "../../locales/en/common.json";
import enRuntimes from "../../locales/en/runtimes.json";
import { RecordedUsageStatus } from "./recorded-usage-status";

const TEST_RESOURCES = { en: { common: enCommon, runtimes: enRuntimes } };

function Wrapper({ children }: { children: ReactNode }) {
  return (
    <I18nProvider locale="en" resources={TEST_RESOURCES}>
      {children}
    </I18nProvider>
  );
}

function row(overrides: Partial<RecordedUsageRow> = {}): RecordedUsageRow {
  return {
    date: "2026-07-15",
    runtime_id: "runtime-1",
    owner_id: "owner-1",
    agent_id: "agent-1",
    provider: "codex",
    source_kind: "task",
    model: "claude-looking-model",
    accounting_generation: "generation-v2",
    confidence: "exact",
    coverage: "complete",
    input_tokens: 100,
    output_tokens: 20,
    cache_read_tokens: 30,
    cache_write_tokens: 0,
    reasoning_tokens: 5,
    event_count: 1,
    task_count: 1,
    ...overrides,
  };
}

function response(
  state: string,
  rows: RecordedUsageRow[] = [],
): RecordedUsageResponse {
  return {
    schema_version: 2,
    rows,
    health: { state },
    quota: { status: "not_enabled", reason: "planned" },
  };
}

afterEach(cleanup);

describe("RecordedUsageStatus", () => {
  it.each([
    ["healthy_zero", "Healthy · no usage"],
    ["stale", "Stale"],
    ["partial", "Partial"],
    ["unconfigured", "Not configured"],
    ["error", "Error"],
  ])("renders %s distinctly", (state, label) => {
    render(<RecordedUsageStatus data={response(state)} />, { wrapper: Wrapper });
    expect(screen.getByText(label)).toBeTruthy();
  });

  it("treats a query failure as error even without a server payload", () => {
    render(<RecordedUsageStatus isError />, { wrapper: Wrapper });
    expect(screen.getByText("Error")).toBeTruthy();
    expect(screen.queryByText("Not configured")).toBeNull();
  });

  it("renders provider and every accounting dimension without model inference", () => {
    render(
      <RecordedUsageStatus data={response("healthy", [row(), row()])} />,
      { wrapper: Wrapper },
    );

    expect(screen.getByText("codex")).toBeTruthy();
    expect(screen.getByText("task")).toBeTruthy();
    expect(screen.getByText("claude-looking-model")).toBeTruthy();
    expect(screen.getByText("generation-v2")).toBeTruthy();
    expect(screen.getByText("exact")).toBeTruthy();
    expect(screen.getByText("complete")).toBeTruthy();
    expect(screen.getByText("300")).toBeTruthy();
    expect(
      screen.getByText(/Provider quota tracking is not enabled/),
    ).toBeTruthy();
  });
});
