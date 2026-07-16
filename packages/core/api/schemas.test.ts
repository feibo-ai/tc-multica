import { describe, expect, it } from "vitest";
import {
  DashboardAgentRunTimeListSchema,
  DashboardAmbientUsageByPersonListSchema,
  DashboardUsageByAgentListSchema,
  DashboardUsageDailyByModelListSchema,
  DashboardUsageDailyListSchema,
  DuplicateIssueErrorBodySchema,
  FleetSelfCheckResultSchema,
  FleetAuditResultSchema,
  FleetLatestReleaseSchema,
  EMPTY_FLEET_SELF_CHECK_RESULT,
  EMPTY_FLEET_AUDIT_RESULT,
  EMPTY_FLEET_LATEST_RELEASE,
  EMPTY_LIST_PROJECTS_RESPONSE,
  EMPTY_PROJECT,
  EMPTY_USER,
  ListIssuesResponseSchema,
  ListProjectsResponseSchema,
  ProjectSchema,
  RuntimeHourlyActivityListSchema,
  RuntimeUsageByAgentListSchema,
  RuntimeUsageByHourListSchema,
  RuntimeUsageListSchema,
  RecordedUsageResponseSchema,
  SquadListSchema,
  SquadSchema,
  UserSchema,
} from "./schemas";
import { parseWithFallback } from "./schema";

const baseIssue = {
  id: "11111111-1111-1111-1111-111111111111",
  workspace_id: "ws-1",
  number: 1,
  identifier: "MUL-1",
  title: "Test",
  description: null,
  status: "todo",
  priority: "medium",
  assignee_type: null,
  assignee_id: null,
  creator_type: "member",
  creator_id: "user-1",
  parent_issue_id: null,
  project_id: null,
  position: 0,
  start_date: null,
  due_date: null,
  metadata: {},
  created_at: "2026-01-01T00:00:00Z",
  updated_at: "2026-01-01T00:00:00Z",
};

describe("IssueSchema (via ListIssuesResponseSchema)", () => {
  it("accepts a primitive metadata KV map", () => {
    const payload = {
      issues: [
        {
          ...baseIssue,
          metadata: { pipeline_status: "waiting", pr_number: 3, is_blocked: true },
        },
      ],
      total: 1,
    };
    const parsed = ListIssuesResponseSchema.parse(payload);
    expect(parsed.issues[0]?.metadata).toEqual({
      pipeline_status: "waiting",
      pr_number: 3,
      is_blocked: true,
    });
  });

  it("defaults metadata to {} when the server omits it (older backend)", () => {
    const { metadata: _omit, ...issueWithoutMetadata } = baseIssue;
    const payload = { issues: [issueWithoutMetadata], total: 1 };
    const parsed = ListIssuesResponseSchema.parse(payload);
    expect(parsed.issues[0]?.metadata).toEqual({});
  });

  it("rejects metadata with non-primitive values (nested object)", () => {
    const payload = {
      issues: [{ ...baseIssue, metadata: { nested: { x: 1 } } }],
      total: 1,
    };
    expect(ListIssuesResponseSchema.safeParse(payload).success).toBe(false);
  });
});

// The duplicate-issue branch in create-issue.tsx feeds ApiError.body
// (typed as `unknown`) through this schema. Any future server drift that
// loses the contract MUST fail the parse so the UI falls back to a normal
// error toast instead of rendering an empty / partial duplicate card.
describe("DuplicateIssueErrorBodySchema", () => {
  const valid = {
    code: "active_duplicate_issue",
    error: "An active issue with this title already exists: MUL-12 – Login bug",
    issue: {
      id: "11111111-1111-1111-1111-111111111111",
      identifier: "MUL-12",
      title: "Login bug",
    },
  };

  it("accepts a well-formed body", () => {
    expect(DuplicateIssueErrorBodySchema.safeParse(valid).success).toBe(true);
  });

  it("accepts unknown extra fields via .loose()", () => {
    const forwardCompat = {
      ...valid,
      hint: "Try a different title",
      issue: { ...valid.issue, workspace_id: "ws-1", status: "todo" },
    };
    expect(DuplicateIssueErrorBodySchema.safeParse(forwardCompat).success).toBe(true);
  });

  it("rejects a renamed code (so renames degrade to the generic toast)", () => {
    const renamed = { ...valid, code: "duplicate_issue" };
    expect(DuplicateIssueErrorBodySchema.safeParse(renamed).success).toBe(false);
  });

  it("rejects a missing issue object", () => {
    const { issue: _omit, ...without } = valid;
    expect(DuplicateIssueErrorBodySchema.safeParse(without).success).toBe(false);
  });

  it("rejects a non-string issue.id", () => {
    const broken = { ...valid, issue: { ...valid.issue, id: 42 } };
    expect(DuplicateIssueErrorBodySchema.safeParse(broken).success).toBe(false);
  });

  it("accepts a missing error field (it is optional)", () => {
    const { error: _omit, ...without } = valid;
    expect(DuplicateIssueErrorBodySchema.safeParse(without).success).toBe(true);
  });
});

// `user.timezone` (Viewing tz) was added in the timezone-architecture RFC.
// A desktop build older than the server — or a server predating the
// `user.timezone` migration — will return a `/api/me` body with no
// `timezone` key. The schema must not fail closed on that: the field
// defaults to `null`, which the frontend resolves to the browser-detected
// tz at render time.
describe("UserSchema timezone drift", () => {
  const base = {
    id: "11111111-1111-1111-1111-111111111111",
    name: "Ada",
    email: "ada@example.com",
  };

  it("defaults timezone to null when the field is absent", () => {
    const parsed = UserSchema.parse(base);
    expect(parsed.timezone).toBe(null);
  });

  it("preserves an explicit IANA timezone", () => {
    const parsed = UserSchema.parse({ ...base, timezone: "Asia/Tokyo" });
    expect(parsed.timezone).toBe("Asia/Tokyo");
  });

  it("accepts an explicit null timezone", () => {
    const parsed = UserSchema.parse({ ...base, timezone: null });
    expect(parsed.timezone).toBe(null);
  });

  // Wrong-type drift: a future server bug sending `timezone` as a number
  // must not throw into the UI. parseWithFallback degrades the whole user
  // object to the explicit fallback (EMPTY_USER) so /api/me callers keep a
  // valid shape instead of white-screening.
  it("falls back to EMPTY_USER when timezone is the wrong type", () => {
    const parsed = parseWithFallback(
      { ...base, timezone: 42 },
      UserSchema,
      EMPTY_USER,
      { endpoint: "GET /api/me" },
    );
    expect(parsed).toBe(EMPTY_USER);
  });
});

describe("SquadListSchema member preview drift", () => {
  const baseSquad = {
    id: "squad-1",
    workspace_id: "ws-1",
    name: "Frontend Squad",
    description: "",
    instructions: "",
    avatar_url: null,
    leader_id: "agent-1",
    creator_id: "user-1",
    created_at: "2026-05-01T00:00:00Z",
    updated_at: "2026-05-01T00:00:00Z",
    archived_at: null,
    archived_by: null,
  };

  it("defaults preview fields when an older backend omits them", () => {
    const parsed = SquadListSchema.parse([baseSquad]);
    expect(parsed[0]?.member_count).toBe(0);
    expect(parsed[0]?.member_preview).toEqual([]);
  });

  it("defaults preview fields on a single squad response", () => {
    const parsed = SquadSchema.parse(baseSquad);
    expect(parsed.member_count).toBe(0);
    expect(parsed.member_preview).toEqual([]);
  });

  it("preserves lightweight member preview rows", () => {
    const parsed = SquadListSchema.parse([
      {
        ...baseSquad,
        member_count: 2,
        member_preview: [
          { member_type: "agent", member_id: "agent-1", role: "leader" },
          { member_type: "member", member_id: "user-2", role: "member" },
        ],
      },
    ]);
    expect(parsed[0]?.member_count).toBe(2);
    expect(parsed[0]?.member_preview).toHaveLength(2);
    expect(parsed[0]?.member_preview?.[0]?.role).toBe("leader");
  });
});

// The unified project tab makes `/api/projects` the workspace landing
// surface, so a drift here would white-screen the whole tab. The contract:
// additive / missing fields degrade gracefully (the card still renders), but
// a structurally broken body fails CLOSED to the explicit fallback rather
// than throwing into the grid. Backs completion criterion #6.
describe("ProjectSchema (unified project tab)", () => {
  const baseProject = {
    id: "33333333-3333-3333-3333-333333333333",
    workspace_id: "ws-1",
    title: "Unify project tab",
    description: null,
    icon: null,
    status: "in_progress",
    priority: "high",
    lead_type: "member",
    lead_id: "user-1",
    dri_user_id: "user-1",
    start_date: "2026-05-01",
    due_date: "2026-06-30",
    created_at: "2026-05-29T00:00:00Z",
    updated_at: "2026-05-29T00:00:00Z",
    issue_count: 5,
    done_count: 2,
    resource_count: 1,
  };

  it("accepts a well-formed list envelope", () => {
    const parsed = ListProjectsResponseSchema.parse({ projects: [baseProject], total: 1 });
    expect(parsed.projects).toHaveLength(1);
    expect(parsed.projects[0]?.title).toBe("Unify project tab");
  });

  it("defaults counts and nullable fields when an older backend omits them", () => {
    const parsed = ProjectSchema.parse({ id: "p-1", workspace_id: "ws-1" });
    expect(parsed.title).toBe("");
    expect(parsed.description).toBe(null);
    expect(parsed.icon).toBe(null);
    expect(parsed.issue_count).toBe(0);
    expect(parsed.done_count).toBe(0);
    expect(parsed.resource_count).toBe(0);
    expect(parsed.status).toBe("planned");
    expect(parsed.priority).toBe("none");
  });

  it("defaults start_date/due_date to null when an older backend omits them", () => {
    const { start_date: _omitStart, due_date: _omitDue, ...withoutDates } = baseProject;
    const parsed = ProjectSchema.parse(withoutDates);
    expect(parsed.start_date).toBe(null);
    expect(parsed.due_date).toBe(null);
  });

  it("preserves explicit calendar-day start_date/due_date strings", () => {
    const parsed = ProjectSchema.parse(baseProject);
    expect(parsed.start_date).toBe("2026-05-01");
    expect(parsed.due_date).toBe("2026-06-30");
  });

  it("accepts a null due_date alongside a set start_date", () => {
    const parsed = ProjectSchema.parse({ ...baseProject, due_date: null });
    expect(parsed.start_date).toBe("2026-05-01");
    expect(parsed.due_date).toBe(null);
  });

  it("fails closed to EMPTY_PROJECT when start_date is a wrong type (number)", () => {
    const parsed = parseWithFallback(
      { ...baseProject, start_date: 20260501 },
      ProjectSchema,
      EMPTY_PROJECT,
      { endpoint: "GET /api/projects/:id" },
    );
    expect(parsed).toBe(EMPTY_PROJECT);
  });

  it("passes an unknown status enum through unchanged (drift downgrades, never crashes)", () => {
    const parsed = ProjectSchema.parse({ ...baseProject, status: "archived" });
    expect(parsed.status).toBe("archived");
  });

  it("catches a wrong-typed status to the default instead of throwing", () => {
    const parsed = ProjectSchema.parse({ ...baseProject, status: 42 });
    expect(parsed.status).toBe("planned");
  });

  it("keeps unknown server-side fields via .loose() (e.g. a future target_date)", () => {
    const parsed = ProjectSchema.parse({ ...baseProject, target_date: "2026-12-31" });
    expect((parsed as Record<string, unknown>).target_date).toBe("2026-12-31");
  });

  it("fails closed to EMPTY_LIST_PROJECTS_RESPONSE on a null projects array", () => {
    const parsed = parseWithFallback(
      { projects: null, total: 0 },
      ListProjectsResponseSchema,
      EMPTY_LIST_PROJECTS_RESPONSE,
      { endpoint: "GET /api/projects" },
    );
    expect(parsed).toBe(EMPTY_LIST_PROJECTS_RESPONSE);
  });

  it("fails closed to EMPTY_PROJECT when the identity field id is missing", () => {
    const { id: _omit, ...withoutId } = baseProject;
    const parsed = parseWithFallback(
      withoutId,
      ProjectSchema,
      EMPTY_PROJECT,
      { endpoint: "GET /api/projects/:id" },
    );
    expect(parsed).toBe(EMPTY_PROJECT);
  });

  it("fails closed when a hard-typed field is wrong (issue_count as string)", () => {
    const parsed = parseWithFallback(
      { ...baseProject, issue_count: "lots" },
      ProjectSchema,
      EMPTY_PROJECT,
      { endpoint: "GET /api/projects/:id" },
    );
    expect(parsed).toBe(EMPTY_PROJECT);
  });
});

// The workspace dashboard and runtime-detail pages were re-pointed at the
// unified `task_usage_hourly` rollup. Every numeric field drives chart /
// KPI math, and string keys (date / agent_id / model) bucket the series.
// The contract these schemas must hold: a row missing a field degrades
// that field to a sane default rather than dropping the WHOLE array to
// the `[]` fallback — one drifted row must not blank the entire chart.
describe("dashboard + runtime usage schema drift", () => {
  it("coerces a missing numeric field to 0 instead of dropping the array", () => {
    const parsed = DashboardUsageDailyListSchema.parse([
      { date: "2026-05-19", model: "claude-opus-4-7", input_tokens: 100 },
    ]);
    expect(parsed).toHaveLength(1);
    expect(parsed[0]?.output_tokens).toBe(0);
    expect(parsed[0]?.cache_read_tokens).toBe(0);
    expect(parsed[0]?.cache_write_tokens).toBe(0);
  });

  it("coerces a missing date key to \"\" so the rest of the series survives", () => {
    const parsed = DashboardUsageDailyListSchema.parse([
      { model: "claude-opus-4-7", input_tokens: 5 },
    ]);
    expect(parsed).toHaveLength(1);
    expect(parsed[0]?.date).toBe("");
  });

  it("coerces a missing agent_id key to \"\" for the agent-runtime panel", () => {
    const parsed = DashboardAgentRunTimeListSchema.parse([
      { total_seconds: 42, task_count: 3, failed_count: 0 },
    ]);
    expect(parsed).toHaveLength(1);
    expect(parsed[0]?.agent_id).toBe("");
  });

  it("coerces a missing agent_id key to \"\" for the usage-by-agent panel", () => {
    const parsed = DashboardUsageByAgentListSchema.parse([
      { model: "claude-opus-4-7", input_tokens: 7 },
    ]);
    expect(parsed[0]?.agent_id).toBe("");
  });

  it("coerces missing fields on every runtime usage schema", () => {
    expect(RuntimeUsageListSchema.parse([{ date: "2026-05-19" }])[0]?.input_tokens).toBe(0);
    expect(RuntimeHourlyActivityListSchema.parse([{ hour: 9 }])[0]?.count).toBe(0);
    expect(RuntimeUsageByAgentListSchema.parse([{ model: "x" }])[0]?.agent_id).toBe("");
    expect(RuntimeUsageByHourListSchema.parse([{ hour: 9 }])[0]?.model).toBe("");
  });

  it("rejects a non-array body so parseWithFallback can return its fallback", () => {
    expect(DashboardUsageDailyListSchema.safeParse(null).success).toBe(false);
    expect(RuntimeUsageListSchema.safeParse({ rows: [] }).success).toBe(false);
  });

  it("keeps unknown server-side fields via .loose()", () => {
    const parsed = RuntimeUsageListSchema.parse([
      { date: "2026-05-19", region: "us-east" },
    ]);
    expect((parsed[0] as Record<string, unknown>).region).toBe("us-east");
  });
});

describe("RecordedUsageResponseSchema", () => {
  it("defaults missing nested fields without throwing", () => {
    const parsed = RecordedUsageResponseSchema.parse({
      rows: [{ provider: "codex", model: "gpt-5.4" }],
    });
    expect(parsed.rows[0]?.source_kind).toBe("");
    expect(parsed.rows[0]?.input_tokens).toBe(0);
    expect(parsed.health.state).toBe("unconfigured");
    expect(parsed.quota.status).toBe("not_enabled");
  });

  it("rejects a non-object boundary payload", () => {
    expect(RecordedUsageResponseSchema.safeParse(null).success).toBe(false);
  });

  it("preserves every accounting dimension and health state", () => {
    const parsed = RecordedUsageResponseSchema.parse({
      schema_version: 2,
      rows: [
        {
          provider: "codex",
          source_kind: "task",
          model: "claude-looking-model",
          accounting_generation: "v2-generation-4",
          confidence: "exact",
          coverage: "complete",
        },
      ],
      health: {
        state: "partial",
        coverage_watermark: "2026-07-15T09:00:00Z",
        updated_at: "2026-07-15T09:05:00Z",
      },
      quota: { status: "not_enabled", reason: "planned" },
    });

    expect(parsed.rows[0]).toMatchObject({
      provider: "codex",
      source_kind: "task",
      model: "claude-looking-model",
      accounting_generation: "v2-generation-4",
      confidence: "exact",
      coverage: "complete",
    });
    expect(parsed.health.state).toBe("partial");
    expect(parsed.health.coverage_watermark).toBe("2026-07-15T09:00:00Z");
    expect(parsed.quota.status).toBe("not_enabled");
  });
});

// Usage v2 (Phase 1): the user-tab leaderboard feed. Like by-person it keeps
// owner_id "" as the unattributed bucket, but it ALSO carries `model` (so the
// client prices per model) and drops the `ambient_tokens` split.
describe("DashboardAmbientUsageByPersonListSchema (drift safety)", () => {
  it("keeps model and owner_id, defaults missing token fields to 0", () => {
    const parsed = DashboardAmbientUsageByPersonListSchema.parse([
      { owner_id: "u1", model: "claude-opus-4-7", input_tokens: 100 },
    ]);
    expect(parsed[0]?.model).toBe("claude-opus-4-7");
    expect(parsed[0]?.owner_id).toBe("u1");
    expect(parsed[0]?.output_tokens).toBe(0);
  });

  it("keeps owner_id \"\" as the unattributed bucket", () => {
    const parsed = DashboardAmbientUsageByPersonListSchema.parse([
      { owner_id: "", model: "m", input_tokens: 50 },
    ]);
    expect(parsed[0]?.owner_id).toBe("");
  });

  // Malformed-response contract: wrong-typed field OR non-array body → [].
  it("falls back to [] on a malformed response", () => {
    expect(
      parseWithFallback(
        [{ owner_id: "u1", input_tokens: "lots" }],
        DashboardAmbientUsageByPersonListSchema,
        [],
        { endpoint: "test" },
      ),
    ).toEqual([]);
    expect(
      parseWithFallback(
        { rows: [] },
        DashboardAmbientUsageByPersonListSchema,
        [],
        { endpoint: "test" },
      ),
    ).toEqual([]);
  });
});

// Usage v2 (Phase 1): the (date, model) bucket shared by BOTH heatmap endpoints
// (ambient/daily by owner, by-agent/daily by agent). A single drifted row must
// not blank the whole heatmap; a structurally broken body fails to [].
describe("DashboardUsageDailyByModelListSchema (drift safety)", () => {
  it("coerces missing token/date fields without dropping the row", () => {
    const parsed = DashboardUsageDailyByModelListSchema.parse([
      { model: "claude-opus-4-7", input_tokens: 9 },
    ]);
    expect(parsed).toHaveLength(1);
    expect(parsed[0]?.date).toBe("");
    expect(parsed[0]?.cache_write_tokens).toBe(0);
  });

  it("falls back to [] on a malformed response", () => {
    expect(
      parseWithFallback(
        [{ date: "2026-05-19", input_tokens: "many" }],
        DashboardUsageDailyByModelListSchema,
        [],
        { endpoint: "test" },
      ),
    ).toEqual([]);
    expect(
      parseWithFallback(
        { rows: [] },
        DashboardUsageDailyByModelListSchema,
        [],
        { endpoint: "test" },
      ),
    ).toEqual([]);
  });
});

describe("TEA-113 fleet update schemas (white-screen defense)", () => {
  it("parses a well-formed fleet self-check response", () => {
    const parsed = parseWithFallback(
      {
        target_version: "v0.4.15",
        force: true,
        triggered: [{ runtime_id: "r1", update_id: "u1" }],
        skipped: [{ runtime_id: "r2", reason: "update_in_progress" }],
        failed: [{ runtime_id: "r4", reason: "redis: connection refused" }],
        unreachable: [{ runtime_id: "r3", reason: "desktop" }],
      },
      FleetSelfCheckResultSchema,
      EMPTY_FLEET_SELF_CHECK_RESULT,
      { endpoint: "test" },
    );
    expect(parsed.target_version).toBe("v0.4.15");
    expect(parsed.triggered).toEqual([{ runtime_id: "r1", update_id: "u1" }]);
    expect(parsed.skipped[0]?.reason).toBe("update_in_progress");
    // failed (trigger-time infra fault) parses into its OWN bucket, distinct
    // from skipped.
    expect(parsed.failed[0]?.reason).toBe("redis: connection refused");
    expect(parsed.unreachable[0]?.reason).toBe("desktop");
  });

  it("defaults missing buckets to [] so an empty self-check still renders", () => {
    const parsed = FleetSelfCheckResultSchema.parse({ target_version: "v0.4.15" });
    expect(parsed.triggered).toEqual([]);
    expect(parsed.skipped).toEqual([]);
    // older server without the failed bucket parses cleanly as [].
    expect(parsed.failed).toEqual([]);
    expect(parsed.unreachable).toEqual([]);
    expect(parsed.force).toBe(false);
  });

  it("falls back to EMPTY on a malformed self-check response", () => {
    expect(
      parseWithFallback(
        "not an object",
        FleetSelfCheckResultSchema,
        EMPTY_FLEET_SELF_CHECK_RESULT,
        { endpoint: "test" },
      ),
    ).toEqual(EMPTY_FLEET_SELF_CHECK_RESULT);
  });

  it("parses audit rows and keeps nullable (B) result columns null until reported", () => {
    const parsed = FleetAuditResultSchema.parse({
      window_seconds: 21600,
      rows: [
        {
          update_id: "u1",
          runtime_id: "r1",
          user_id: "user-1",
          target_version: "v0.4.15",
          force: false,
          triggered_at: "2026-06-16T00:00:00Z",
          report_status: null,
          report_source: null,
          reported_at: null,
        },
      ],
    });
    expect(parsed.rows[0]?.report_status).toBeNull();
    expect(parsed.rows[0]?.report_source).toBeNull();
    expect(parsed.rows[0]?.reported_at).toBeNull();
  });

  it("coerces a missing (B) result column to null on an audit row", () => {
    const parsed = FleetAuditResultSchema.parse({
      window_seconds: 0,
      rows: [
        {
          update_id: "u1",
          runtime_id: "r1",
          user_id: "user-1",
          target_version: "v0.4.15",
          triggered_at: "2026-06-16T00:00:00Z",
        },
      ],
    });
    expect(parsed.rows[0]?.report_status).toBeNull();
    expect(parsed.rows[0]?.force).toBe(false);
  });

  it("keeps an unknown report_source value parsing (lenient enum) rather than crashing", () => {
    const parsed = FleetAuditResultSchema.parse({
      window_seconds: 0,
      rows: [
        {
          update_id: "u1",
          runtime_id: "r1",
          user_id: "user-1",
          target_version: "v0.4.15",
          triggered_at: "2026-06-16T00:00:00Z",
          report_status: "some_future_state",
          report_source: "some_future_source",
          reported_at: "2026-06-16T00:01:00Z",
        },
      ],
    });
    expect(parsed.rows[0]?.report_status).toBe("some_future_state");
    expect(parsed.rows[0]?.report_source).toBe("some_future_source");
  });

  it("falls back to EMPTY on a malformed audit response", () => {
    expect(
      parseWithFallback(
        { rows: "nope" },
        FleetAuditResultSchema,
        EMPTY_FLEET_AUDIT_RESULT,
        { endpoint: "test" },
      ),
    ).toEqual(EMPTY_FLEET_AUDIT_RESULT);
  });

  it("parses the latest-release response and defaults missing fields to \"\"", () => {
    expect(FleetLatestReleaseSchema.parse({ tag_name: "v0.4.15", html_url: "u" })).toMatchObject({
      tag_name: "v0.4.15",
      html_url: "u",
    });
    expect(FleetLatestReleaseSchema.parse({})).toEqual(EMPTY_FLEET_LATEST_RELEASE);
  });
});
