"use client";

import { useCallback, useMemo, useState } from "react";
import { Plus, FolderKanban, Rows3, LayoutGrid, Search, ListTodo, ChevronDown, ChevronRight } from "lucide-react";
import { useQuery } from "@tanstack/react-query";
import { projectListOptions } from "@multica/core/projects/queries";
import { useUpdateProject } from "@multica/core/projects/mutations";
import { useWorkspaceId } from "@multica/core/hooks";
import { useWorkspacePaths } from "@multica/core/paths";
import { useActorName } from "@multica/core/workspace/hooks";
import { useModalStore } from "@multica/core/modals";
import { AppLink } from "../../navigation";
import { IssuesSurface } from "../../issues/components";
import { ActorAvatar } from "../../common/actor-avatar";
import { ActorAvatar as ActorAvatarBase } from "@multica/ui/components/common/actor-avatar";
import { Skeleton } from "@multica/ui/components/ui/skeleton";
import { Button } from "@multica/ui/components/ui/button";
import { Input } from "@multica/ui/components/ui/input";
import {
  Tooltip,
  TooltipTrigger,
  TooltipContent,
} from "@multica/ui/components/ui/tooltip";
import { cn } from "@multica/ui/lib/utils";
import type { Project, UpdateProjectRequest } from "@multica/core/types";
import { PageHeader } from "../../layout/page-header";
import { ProjectIcon } from "./project-icon";
import { useT } from "../../i18n";
import { matchesPinyin } from "../../editor/extensions/pinyin-match";
import { useFormatRelativeDate } from "./labels";
import { useProjectViewStore } from "@multica/core/projects";
import { ProjectStatusBadge, ProjectPriorityBadge, ProjectHealthBadge } from "./project-badge";
import { ProjectLeadPicker } from "./project-lead-picker";
import { ProjectDatePicker } from "./project-date-picker";

const COMPACT_GRID = "grid w-full min-w-[908px] grid-cols-[24px_minmax(200px,1fr)_96px_96px_80px_80px_80px_88px_80px]";

function ProjectCard({ project }: { project: Project }) {
  const { t } = useT("projects");
  const wsPaths = useWorkspacePaths();
  const formatRelativeDate = useFormatRelativeDate();
  const updateProject = useUpdateProject();

  const handleUpdate = useCallback(
    (data: UpdateProjectRequest) => {
      updateProject.mutate({ id: project.id, ...data });
    },
    [project.id, updateProject],
  );

  const progressPercent = project.issue_count > 0 ? Math.round((project.done_count / project.issue_count) * 100) : 0;

  return (
    <div className="group/card flex flex-col rounded-md border bg-card hover:border-primary/50 transition-colors">
      <div className="p-3 pb-2">
        <div className="flex items-center gap-2">
          <AppLink
            href={wsPaths.projectDetail(project.id)}
            className="flex items-center gap-2 min-w-0 flex-1"
          >
            <ProjectIcon project={project} size="sm" />
            <h3 className="font-medium text-sm truncate">{project.title}</h3>
          </AppLink>
          <ProjectStatusBadge project={project} handleUpdate={handleUpdate} triggerClassName="shrink-0" />
        </div>

        <div className="flex items-center justify-between gap-2 pt-2">
          <ProjectHealthBadge project={project} />
          {project.issue_count > 0 ? (
            <div className="flex items-center gap-1.5">
              <div className="relative h-4 w-4">
                <svg className="h-4 w-4 -rotate-90" viewBox="0 0 16 16">
                  <circle
                    className="text-muted"
                    strokeWidth="2"
                    stroke="currentColor"
                    fill="none"
                    r="6"
                    cx="8"
                    cy="8"
                  />
                  <circle
                    className="text-emerald-500"
                    strokeWidth="2"
                    stroke="currentColor"
                    fill="none"
                    r="6"
                    cx="8"
                    cy="8"
                    strokeDasharray={`${progressPercent * 0.377} 37.7`}
                    strokeLinecap="round"
                  />
                </svg>
              </div>
              <span className="text-[10px] text-muted-foreground tabular-nums">
                {project.done_count}/{project.issue_count}
              </span>
            </div>
          ) : (
            <span className="text-[10px] text-muted-foreground">{t(($) => $.detail.no_issues_yet)}</span>
          )}
        </div>
      </div>

      <div className="flex items-center justify-between px-3 pb-3 border-t mt-0 pt-2">
        <ProjectLeadPicker
          project={project}
          handleUpdate={handleUpdate}
          renderTrigger={(leadName) => (
            <button type="button" className="flex items-center gap-1.5 rounded px-1.5 py-0.5 -mx-1.5 hover:bg-accent/60 transition-colors cursor-pointer">
              {project.lead_type && project.lead_id ? (
                <ActorAvatar actorType={project.lead_type} actorId={project.lead_id} size={20} enableHoverCard />
              ) : (
                <span className="inline-flex h-5 w-5 rounded-full border border-dashed border-muted-foreground/30" />
              )}
              <span className="text-[10px] text-muted-foreground truncate max-w-[60px]">
                {leadName ?? t(($) => $.lead.no_lead)}
              </span>
            </button>
          )}
        />

        <div className="flex min-w-0 items-center gap-2">
          <ProjectPriorityBadge project={project} handleUpdate={handleUpdate} align="start" />
          {project.start_date && (
            <span className="flex min-w-0 shrink items-center truncate text-[10px]">
              <ProjectDatePicker
                kind="start"
                value={project.start_date}
                onChange={(v) => handleUpdate({ start_date: v })}
                align="end"
              />
            </span>
          )}
          <span className="flex min-w-0 shrink items-center truncate text-[10px]">
            <ProjectDatePicker
              kind="due"
              value={project.due_date}
              onChange={(v) => handleUpdate({ due_date: v })}
              align="end"
            />
          </span>
          <span className="shrink-0 text-[10px] text-muted-foreground">
            {formatRelativeDate(project.created_at)}
          </span>
        </div>
      </div>
    </div>
  );
}

function ProjectCardCompact({ project }: { project: Project }) {
  const wsPaths = useWorkspacePaths();
  const formatRelativeDate = useFormatRelativeDate();
  const updateProject = useUpdateProject();

  const handleUpdate = useCallback(
    (data: UpdateProjectRequest) => {
      updateProject.mutate({ id: project.id, ...data });
    },
    [project.id, updateProject],
  );

  return (
    <div className={cn(COMPACT_GRID, "h-10 items-center gap-2 px-4 text-sm transition-colors hover:bg-accent/40 border-b")}>
      <ProjectIcon project={project} size="sm" />
      <AppLink
        href={wsPaths.projectDetail(project.id)}
        className="flex items-center justify-start gap-2 min-w-0 overflow-hidden"
      >
        <span className="font-medium truncate text-left">{project.title}</span>
      </AppLink>

      <div className="flex items-center justify-start">
        <ProjectPriorityBadge project={project} handleUpdate={handleUpdate} align="start" />
      </div>

      <div className="flex items-center justify-start">
        <ProjectStatusBadge project={project} handleUpdate={handleUpdate} align="start" />
      </div>

      <span className="flex items-center justify-start gap-1.5 text-xs text-muted-foreground tabular-nums">
        {project.issue_count > 0 ? `${project.done_count}/${project.issue_count}` : "--"}
      </span>

      <ProjectLeadPicker
        project={project}
        handleUpdate={handleUpdate}
        align="start"
        renderTrigger={(leadName) => (
          <button type="button" className="flex items-center justify-start gap-1.5 rounded px-1 py-0.5 hover:bg-accent/60 transition-colors cursor-pointer">
            <span className="shrink-0">
              {project.lead_type && project.lead_id ? (
                <ActorAvatar actorType={project.lead_type} actorId={project.lead_id} size={20} enableHoverCard />
              ) : (
                <span className="inline-flex h-5 w-5 rounded-full border border-dashed border-muted-foreground/30" />
              )}
            </span>
            <span className="text-xs text-muted-foreground truncate max-w-[50px]">
              {leadName ?? "--"}
            </span>
          </button>
        )}
      />

      <div className="flex min-w-0 items-center justify-start">
        <ProjectDatePicker
          kind="start"
          value={project.start_date}
          onChange={(v) => handleUpdate({ start_date: v })}
          align="end"
        />
      </div>

      <div className="flex min-w-0 items-center justify-start">
        <ProjectDatePicker
          kind="due"
          value={project.due_date}
          onChange={(v) => handleUpdate({ due_date: v })}
          align="end"
        />
      </div>

      <span className="text-left text-xs text-muted-foreground tabular-nums">
        {formatRelativeDate(project.created_at)}
      </span>
    </div>
  );
}

// ---------------------------------------------------------------------------
// Lead grouping — the projects grid is grouped by 负责人 (project lead) so the
// board reads as "whose projects are these" rather than one flat wall. A lead
// is polymorphic (member or agent); projects with no lead collect into a
// trailing "unassigned" bucket. Grouping is pure client-side over the
// already-fetched list, so it needs no extra query.
// ---------------------------------------------------------------------------

interface LeadGroup {
  key: string;
  leadType: "member" | "agent" | null;
  leadId: string | null;
  name: string;
  projects: Project[];
}

function buildLeadGroups(
  projects: Project[],
  getActorName: (type: string, id: string) => string,
  unassignedLabel: string,
): LeadGroup[] {
  const groups = new Map<string, LeadGroup>();
  for (const project of projects) {
    const hasLead = Boolean(project.lead_type && project.lead_id);
    const key = hasLead ? `${project.lead_type}:${project.lead_id}` : "unassigned";
    let group = groups.get(key);
    if (!group) {
      group = {
        key,
        leadType: hasLead ? project.lead_type : null,
        leadId: hasLead ? project.lead_id : null,
        name:
          project.lead_type && project.lead_id
            ? getActorName(project.lead_type, project.lead_id)
            : unassignedLabel,
        projects: [],
      };
      groups.set(key, group);
    }
    group.projects.push(project);
  }
  // Named leads alphabetically; the unassigned bucket always trails so the
  // projects still needing a lead read as the loose ends at the bottom.
  return [...groups.values()].sort((a, b) => {
    if (a.key === "unassigned") return 1;
    if (b.key === "unassigned") return -1;
    return a.name.localeCompare(b.name, undefined, { sensitivity: "base" });
  });
}

function LeadGroupHeader({
  group,
  collapsed,
  onToggle,
  compact,
}: {
  group: LeadGroup;
  collapsed: boolean;
  onToggle: () => void;
  compact?: boolean;
}) {
  const { getActorInitials, getActorAvatarUrl } = useActorName();
  const Chevron = collapsed ? ChevronRight : ChevronDown;
  return (
    <button
      type="button"
      onClick={onToggle}
      aria-expanded={!collapsed}
      className={cn(
        "flex w-full items-center gap-2 text-left transition-colors",
        compact
          ? "h-9 border-b bg-muted/20 px-4 hover:bg-muted/40"
          : "rounded-md px-1.5 py-1 hover:bg-accent/40",
      )}
    >
      <Chevron className="size-4 shrink-0 text-muted-foreground" />
      {group.leadType && group.leadId ? (
        <ActorAvatarBase
          name={group.name}
          initials={getActorInitials(group.leadType, group.leadId)}
          avatarUrl={getActorAvatarUrl(group.leadType, group.leadId)}
          isAgent={group.leadType === "agent"}
          size={20}
        />
      ) : (
        <span className="inline-flex h-5 w-5 shrink-0 rounded-full border border-dashed border-muted-foreground/40" />
      )}
      <span className="truncate text-sm font-medium">{group.name}</span>
      <span className="rounded bg-muted px-1.5 py-0.5 text-[10px] font-medium tabular-nums text-muted-foreground">
        {group.projects.length}
      </span>
    </button>
  );
}

export function ProjectsPage() {
  const { t } = useT("projects");
  const wsId = useWorkspaceId();
  const { getActorName } = useActorName();
  // The unified tab's top-level sub-view. Defaults to the project grid
  // (completion criterion #2); the "All Issues" toggle swaps in the
  // cross-project flat issue surface. Ephemeral UI state — entering the tab
  // always lands on Projects. The grid/compact preference below is a separate,
  // persisted choice that only applies within the Projects sub-view.
  const [mainView, setMainView] = useState<"projects" | "allIssues">("projects");
  const viewMode = useProjectViewStore((s) => s.viewMode);
  const setViewMode = useProjectViewStore((s) => s.setViewMode);
  const collapsedLeadGroups = useProjectViewStore((s) => s.collapsedLeadGroups);
  const toggleLeadGroup = useProjectViewStore((s) => s.toggleLeadGroup);
  const collapsedSet = useMemo(() => new Set(collapsedLeadGroups), [collapsedLeadGroups]);
  const isCompact = viewMode === "compact";
  // The "Without DRI" chip toggles a server-side filter (the backend route
  // GET /api/projects?without_dri=true returns the triage list of projects
  // missing a DRI per SOP v0.4 P-5). The flag is part of the queryKey so the
  // default and triage caches stay isolated — switching the chip swaps the
  // cached row set rather than blowing away the full list.
  const [withoutDri, setWithoutDri] = useState(false);
  const { data: projects = [], isLoading } = useQuery(
    projectListOptions(wsId, { withoutDri }),
  );
  const openCreateProject = () => useModalStore.getState().open("create-project");

  const [search, setSearch] = useState("");
  const filteredProjects = useMemo(() => {
    const q = search.trim().toLowerCase();
    if (!q) return projects;
    return projects.filter((p) =>
      p.title.toLowerCase().includes(q) || matchesPinyin(p.title, q)
    );
  }, [projects, search]);

  const unassignedLabel = t(($) => $.group.unassigned);
  const leadGroups = useMemo(
    () => buildLeadGroups(filteredProjects, getActorName, unassignedLabel),
    [filteredProjects, getActorName, unassignedLabel],
  );

  return (
    <div className="flex flex-1 min-h-0 flex-col">
      <PageHeader className="justify-between px-5">
        <div className="flex items-center gap-0.5 rounded-md bg-muted p-0.5">
          <button
            type="button"
            onClick={() => setMainView("projects")}
            className={cn(
              "inline-flex items-center gap-1.5 rounded px-2.5 py-1 text-xs font-medium transition-colors",
              mainView === "projects" ? "bg-background text-foreground shadow-sm" : "text-muted-foreground hover:text-foreground",
            )}
          >
            <FolderKanban className="size-3.5" />
            {t(($) => $.page.view_projects)}
          </button>
          <button
            type="button"
            onClick={() => setMainView("allIssues")}
            className={cn(
              "inline-flex items-center gap-1.5 rounded px-2.5 py-1 text-xs font-medium transition-colors",
              mainView === "allIssues" ? "bg-background text-foreground shadow-sm" : "text-muted-foreground hover:text-foreground",
            )}
          >
            <ListTodo className="size-3.5" />
            {t(($) => $.page.view_all_issues)}
          </button>
        </div>
        {mainView === "projects" && (
          <Button size="sm" variant="outline" onClick={openCreateProject}>
            <Plus className="h-3.5 w-3.5 mr-1" />
            {t(($) => $.page.new_project)}
          </Button>
        )}
      </PageHeader>

      {mainView === "allIssues" ? (
        <IssuesSurface />
      ) : (
      <div className="flex flex-1 min-h-0 flex-col overflow-hidden">
        {(projects.length > 0 || isLoading || withoutDri) && (
          <div className="flex h-12 shrink-0 items-center justify-between border-b px-4 gap-2 sm:gap-3">
            <div className="flex items-center gap-2 flex-1 sm:flex-none min-w-0">
              <div className="relative flex-1 sm:flex-none">
                <Search className="pointer-events-none absolute left-2.5 top-1/2 h-3.5 w-3.5 -translate-y-1/2 text-muted-foreground" />
                <Input
                  value={search}
                  onChange={(e) => setSearch(e.target.value)}
                  placeholder={t(($) => $.page.search_placeholder)}
                  className="h-8 w-full sm:w-64 pl-8 text-sm"
                />
              </div>
              <Tooltip>
                <TooltipTrigger
                  render={
                    <Button
                      type="button"
                      size="sm"
                      variant="outline"
                      aria-pressed={withoutDri}
                      onClick={() => setWithoutDri((v) => !v)}
                      className={cn(
                        "shrink-0",
                        withoutDri
                          ? "bg-accent text-accent-foreground hover:bg-accent/80"
                          : "text-muted-foreground",
                      )}
                    >
                      {t(($) => $.filters.without_dri)}
                    </Button>
                  }
                />
                <TooltipContent side="bottom">
                  {t(($) => $.filters.without_dri_description)}
                </TooltipContent>
              </Tooltip>
            </div>

            <div className="flex items-center gap-2 sm:gap-4 shrink-0">
              <span className="hidden sm:inline-block font-mono text-xs tabular-nums text-muted-foreground/70">
                {filteredProjects.length} / {projects.length}
              </span>
              <div className="flex items-center gap-0.5 rounded-md bg-muted p-0.5">
                <button
                  type="button"
                  onClick={() => setViewMode("compact")}
                  className={cn(
                    "inline-flex items-center gap-1.5 rounded p-1 sm:px-2.5 sm:py-1 text-xs font-medium transition-colors",
                    isCompact ? "bg-background text-foreground shadow-sm" : "text-muted-foreground hover:text-foreground"
                  )}
                >
                  <Rows3 className="size-3.5" />
                  <span className="hidden sm:inline-block">{t(($) => $.page.view_compact)}</span>
                </button>
                <button
                  type="button"
                  onClick={() => setViewMode("comfortable")}
                  className={cn(
                    "inline-flex items-center gap-1.5 rounded p-1 sm:px-2.5 sm:py-1 text-xs font-medium transition-colors",
                    !isCompact ? "bg-background text-foreground shadow-sm" : "text-muted-foreground hover:text-foreground"
                  )}
                >
                  <LayoutGrid className="size-3.5" />
                  <span className="hidden sm:inline-block">{t(($) => $.page.view_comfortable)}</span>
                </button>
              </div>
            </div>
          </div>
        )}

        <div key={viewMode} className={cn("flex-1", isCompact ? "overflow-hidden flex flex-col" : "overflow-y-auto")}>
          {isLoading ? (
            isCompact ? (
              <div className="pt-4 mx-5 overflow-x-auto rounded-md border pb-4 mb-5">
                <div className="min-w-[908px]">
                  <div className={cn(COMPACT_GRID, "h-10 items-center gap-2 px-4 border-b")}>
                    <Skeleton className="h-6 w-6 rounded" />
                    <Skeleton className="h-4 w-48" />
                  </div>
                  {Array.from({ length: 6 }).map((_, i) => (
                    <div key={i} className={cn(COMPACT_GRID, "h-10 items-center gap-2 px-4 border-b")}>
                      <Skeleton className="h-6 w-6 rounded" />
                      <Skeleton className="h-4 w-48" />
                    </div>
                  ))}
                </div>
              </div>
            ) : (
              <div className="pt-4 grid grid-cols-1 sm:grid-cols-2 lg:grid-cols-4 gap-3 px-5">
                {Array.from({ length: 8 }).map((_, i) => (
                  <div key={i} className="flex flex-col rounded-md border p-3 gap-2">
                    <div className="flex items-center gap-2">
                      <Skeleton className="h-8 w-8 rounded" />
                      <Skeleton className="h-4 w-3/4" />
                    </div>
                    <div className="flex gap-1.5">
                      <Skeleton className="h-5 w-16 rounded" />
                      <Skeleton className="h-5 w-20 rounded" />
                    </div>
                    <div className="flex items-center justify-between">
                      <Skeleton className="h-5 w-5 rounded-full" />
                      <Skeleton className="h-3 w-12" />
                    </div>
                  </div>
                ))}
              </div>
            )
          ) : projects.length === 0 ? (
            withoutDri ? (
              // Triage view, no rows: every project already has a DRI. This
              // is a "clean board" message, not a first-time empty state —
              // don't offer the create CTA here.
              <div className="flex flex-col items-center justify-center py-24 text-muted-foreground">
                <FolderKanban className="h-10 w-10 mb-3 opacity-30" />
                <p className="text-sm">{t(($) => $.page.empty_without_dri)}</p>
              </div>
            ) : (
              <div className="flex flex-col items-center justify-center py-24 text-muted-foreground">
                <FolderKanban className="h-10 w-10 mb-3 opacity-30" />
                <p className="text-sm">{t(($) => $.page.empty)}</p>
                <Button size="sm" variant="outline" className="mt-3" onClick={openCreateProject}>
                  {t(($) => $.page.create_first)}
                </Button>
              </div>
            )
          ) : filteredProjects.length === 0 ? (
            <div className="flex flex-col items-center justify-center py-24 text-muted-foreground">
              <Search className="h-10 w-10 mb-3 opacity-30" />
              <p className="text-sm">{t(($) => $.page.no_search_results)}</p>
            </div>
          ) : isCompact ? (
            <div className="mt-4 mx-5 rounded-md border mb-5 overflow-auto flex-1">
              <div className="min-w-[908px]">
                <div className={cn(COMPACT_GRID, "h-8 shrink-0 items-center gap-2 px-4 text-xs font-medium text-muted-foreground border-b bg-muted/30 backdrop-blur sticky top-0 z-10")}>
                  <span />
                  <span className="text-left">{t(($) => $.table.name)}</span>
                  <span className="text-left">{t(($) => $.table.priority)}</span>
                  <span className="text-left">{t(($) => $.table.status)}</span>
                  <span className="text-left">{t(($) => $.table.progress)}</span>
                  <span className="text-left">{t(($) => $.table.lead)}</span>
                  <span className="text-left">{t(($) => $.table.start_date)}</span>
                  <span className="text-left">{t(($) => $.table.due_date)}</span>
                  <span className="text-left">{t(($) => $.table.created)}</span>
                </div>
                <div className="pb-4">
                  {leadGroups.map((group) => {
                    const collapsed = collapsedSet.has(group.key);
                    return (
                      <div key={group.key}>
                        <LeadGroupHeader
                          group={group}
                          collapsed={collapsed}
                          onToggle={() => toggleLeadGroup(group.key)}
                          compact
                        />
                        {!collapsed &&
                          group.projects.map((project) => (
                            <ProjectCardCompact key={project.id} project={project} />
                          ))}
                      </div>
                    );
                  })}
                </div>
              </div>
            </div>
          ) : (
            <div className="flex flex-col gap-4 px-5 pt-4 pb-5">
              {leadGroups.map((group) => {
                const collapsed = collapsedSet.has(group.key);
                return (
                  <div key={group.key}>
                    <LeadGroupHeader
                      group={group}
                      collapsed={collapsed}
                      onToggle={() => toggleLeadGroup(group.key)}
                    />
                    {!collapsed && (
                      <div className="mt-2 grid grid-cols-1 gap-3 sm:grid-cols-2 lg:grid-cols-4">
                        {group.projects.map((project) => (
                          <ProjectCard key={project.id} project={project} />
                        ))}
                      </div>
                    )}
                  </div>
                );
              })}
            </div>
          )}
        </div>
      </div>
      )}
    </div>
  );
}
