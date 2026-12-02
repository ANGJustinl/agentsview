import { m } from "../i18n/index.js";

// Management remains reachable even if no business page is enabled.
export const PERSONAL_PAGES = [
  {
    id: "desk",
    get label() {
      return m.nav_personal_desk();
    },
  },
  {
    id: "sessions",
    get label() {
      return m.nav_sessions();
    },
  },
  {
    id: "usage",
    get label() {
      return m.nav_usage();
    },
  },
  {
    id: "activity",
    get label() {
      return m.nav_activity();
    },
  },
  {
    id: "recall",
    get label() {
      return m.nav_recall();
    },
  },
  {
    id: "pinned",
    get label() {
      return m.nav_pinned();
    },
  },
  {
    id: "quality",
    get label() {
      return m.nav_quality();
    },
  },
  {
    id: "friction",
    get label() {
      return m.nav_friction();
    },
  },
  {
    id: "trash",
    get label() {
      return m.nav_trash();
    },
  },
  {
    id: "recent-edits",
    get label() {
      return m.nav_recent_edits();
    },
  },
  {
    id: "data",
    get label() {
      return m.nav_data();
    },
  },
] as const;

export type PersonalPageId = (typeof PERSONAL_PAGES)[number]["id"];
