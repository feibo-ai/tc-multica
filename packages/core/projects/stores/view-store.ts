"use client";

import { create } from "zustand";
import { createJSONStorage, persist } from "zustand/middleware";
import { createWorkspaceAwareStorage, registerForWorkspaceRehydration } from "../../platform/workspace-storage";
import { defaultStorage } from "../../platform/storage";

export type ProjectViewMode = "compact" | "comfortable";

export interface ProjectViewState {
  viewMode: ProjectViewMode;
  setViewMode: (mode: ProjectViewMode) => void;
  // Lead-group collapse state for the grouped projects grid. Stored as a plain
  // array (not a Set) so it round-trips through JSON persistence; membership is
  // an O(n) check but n = number of leads (tens at most). Group keys are
  // `${lead_type}:${lead_id}` for assigned leads and "unassigned" for the
  // no-lead bucket — see buildLeadGroups in projects-page.tsx. Default empty =
  // every group expanded on first visit.
  collapsedLeadGroups: string[];
  toggleLeadGroup: (key: string) => void;
}

export const useProjectViewStore = create<ProjectViewState>()(
  persist(
    (set) => ({
      // The merged project tab opens on the enriched card grid by default
      // (unified-project-tab completion criterion #2). Users who prefer the
      // compact table still have their choice persisted per workspace.
      viewMode: "comfortable",
      setViewMode: (mode) => set({ viewMode: mode }),
      collapsedLeadGroups: [],
      toggleLeadGroup: (key) =>
        set((state) => ({
          collapsedLeadGroups: state.collapsedLeadGroups.includes(key)
            ? state.collapsedLeadGroups.filter((k) => k !== key)
            : [...state.collapsedLeadGroups, key],
        })),
    }),
    {
      name: "multica_projects_view",
      storage: createJSONStorage(() => createWorkspaceAwareStorage(defaultStorage)),
      partialize: (state) => ({
        viewMode: state.viewMode,
        collapsedLeadGroups: state.collapsedLeadGroups,
      }),
      merge: (persisted, current) => {
        if (!persisted) return { ...current, viewMode: "comfortable" };
        return { ...current, ...(persisted as Partial<ProjectViewState>) };
      },
    }
  )
);

registerForWorkspaceRehydration(() => useProjectViewStore.persist.rehydrate());