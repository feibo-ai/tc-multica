"use client";

import { useMemo } from "react";
import type { RecordedUsageResponse, RecordedUsageRow } from "@multica/core/types";
import { useT } from "../../i18n";

interface RecordedUsageDimensionRow {
  key: string;
  provider: string;
  sourceKind: string;
  model: string;
  accountingGeneration: string;
  confidence: string;
  coverage: string;
  tokens: number;
}

function aggregateDimensions(
  rows: readonly RecordedUsageRow[],
): RecordedUsageDimensionRow[] {
  const dimensions = new Map<string, RecordedUsageDimensionRow>();
  for (const row of rows) {
    const key = JSON.stringify([
      row.provider,
      row.source_kind,
      row.model,
      row.accounting_generation,
      row.confidence,
      row.coverage,
    ]);
    const tokens =
      row.input_tokens +
      row.output_tokens +
      row.cache_read_tokens +
      row.cache_write_tokens;
    const current = dimensions.get(key);
    if (current) {
      current.tokens += tokens;
      continue;
    }
    dimensions.set(key, {
      key,
      provider: row.provider,
      sourceKind: row.source_kind,
      model: row.model,
      accountingGeneration: row.accounting_generation,
      confidence: row.confidence,
      coverage: row.coverage,
      tokens,
    });
  }
  return [...dimensions.values()].toSorted(
    (left, right) => right.tokens - left.tokens || left.key.localeCompare(right.key),
  );
}

function dimensionValue(value: string): string {
  return value || "\u2014";
}

export function RecordedUsageDimensions({
  rows,
  limit = 8,
}: {
  rows: readonly RecordedUsageRow[];
  limit?: number;
}) {
  const { t } = useT("runtimes");
  const dimensions = useMemo(() => aggregateDimensions(rows), [rows]);
  const visible = dimensions.slice(0, limit);

  return (
    <div className="mt-3 border-t pt-3" data-testid="recorded-usage-dimensions">
      <div className="mb-2 text-[11px] font-medium uppercase tracking-wider text-muted-foreground">
        {t(($) => $.usage.recorded_dimensions_title)}
      </div>
      {visible.length === 0 ? (
        <p className="text-xs text-muted-foreground">
          {t(($) => $.usage.recorded_dimensions_empty)}
        </p>
      ) : (
        <div className="overflow-x-auto">
          <div className="min-w-[720px]">
            <div className="grid grid-cols-[0.8fr_0.8fr_1.35fr_1fr_1fr_1fr_0.7fr] gap-2 border-b pb-1.5 text-[10px] font-medium uppercase tracking-wide text-muted-foreground">
              <span>{t(($) => $.usage.recorded_provider)}</span>
              <span>{t(($) => $.usage.recorded_source_kind)}</span>
              <span>{t(($) => $.usage.recorded_model)}</span>
              <span>{t(($) => $.usage.recorded_generation)}</span>
              <span>{t(($) => $.usage.recorded_confidence)}</span>
              <span>{t(($) => $.usage.recorded_coverage)}</span>
              <span className="text-right">
                {t(($) => $.usage.recorded_tokens)}
              </span>
            </div>
            <div className="divide-y">
              {visible.map((row) => (
                <div
                  key={row.key}
                  className="grid grid-cols-[0.8fr_0.8fr_1.35fr_1fr_1fr_1fr_0.7fr] gap-2 py-1.5 text-xs"
                >
                  <span className="truncate font-medium" title={row.provider}>
                    {dimensionValue(row.provider)}
                  </span>
                  <span className="truncate" title={row.sourceKind}>
                    {dimensionValue(row.sourceKind)}
                  </span>
                  <span className="truncate" title={row.model}>
                    {dimensionValue(row.model)}
                  </span>
                  <span className="truncate" title={row.accountingGeneration}>
                    {dimensionValue(row.accountingGeneration)}
                  </span>
                  <span className="truncate" title={row.confidence}>
                    {dimensionValue(row.confidence)}
                  </span>
                  <span className="truncate" title={row.coverage}>
                    {dimensionValue(row.coverage)}
                  </span>
                  <span className="text-right tabular-nums">
                    {row.tokens.toLocaleString()}
                  </span>
                </div>
              ))}
            </div>
          </div>
        </div>
      )}
      {dimensions.length > visible.length ? (
        <p className="mt-1.5 text-xs text-muted-foreground">
          {t(($) => $.usage.recorded_dimensions_more, {
            count: dimensions.length - visible.length,
          })}
        </p>
      ) : null}
    </div>
  );
}

export function RecordedUsageStatus({
  data,
  isError = false,
  showDimensions = true,
}: {
  data?: RecordedUsageResponse;
  isError?: boolean;
  showDimensions?: boolean;
}) {
  const { t } = useT("runtimes");
  const state = isError ? "error" : (data?.health?.state ?? "unconfigured");
  const labels: Record<string, string> = {
    healthy: t(($) => $.usage.recorded_state_healthy),
    healthy_zero: t(($) => $.usage.recorded_state_no_usage),
    stale: t(($) => $.usage.recorded_state_stale),
    partial: t(($) => $.usage.recorded_state_partial),
    unconfigured: t(($) => $.usage.recorded_state_unconfigured),
    error: t(($) => $.usage.recorded_state_error),
  };
  const warning = state === "stale" || state === "partial" || state === "error";

  return (
    <div className="rounded-lg border bg-muted/30 px-4 py-3">
      <div className="flex flex-wrap items-center justify-between gap-2">
        <div className="text-sm font-medium">
          {t(($) => $.usage.recorded_title)}
        </div>
        <span
          className={`rounded-full border px-2 py-0.5 text-xs font-medium ${
            warning
              ? "border-warning/30 bg-warning/10 text-warning"
              : "border-border bg-background text-muted-foreground"
          }`}
        >
          {labels[state] ?? t(($) => $.usage.recorded_state_unknown)}
        </span>
      </div>
      <p className="mt-1 text-xs leading-relaxed text-muted-foreground">
        {t(($) => $.usage.recorded_description)}
      </p>
      {(data?.quota?.status ?? "not_enabled") === "not_enabled" ? (
        <p className="mt-1 text-xs text-muted-foreground">
          {t(($) => $.usage.recorded_quota_not_enabled)}
        </p>
      ) : null}
      {showDimensions ? <RecordedUsageDimensions rows={data?.rows ?? []} /> : null}
    </div>
  );
}
