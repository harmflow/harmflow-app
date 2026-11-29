// @vitest-environment happy-dom
// Drives the dashboard's shell in a DOM: ⌘B and the sidebar's own control collapse the sidebar to its icons and expand
// it again, the choice outlives a restart, and the daemon's connection state is the topbar's alone. ⌘N opens the
// template picker as the topbar's New task does (harmflow-app#169). ⌘1 to ⌘6 open the sidebar's screens in its order,
// as a click on each does (harmflow-app#647). ⌘S saves only in a task editor (harmflow-app#230).
// Every way out of a task editor with unsaved changes asks first, and each template pick opens an editor of its own
// (harmflow-app#170); a new GitHub task starts as the copy of the agent its type selects (harmflow-app#280). Every
// place a task is created offers the daemon's templates, and a pick has the daemon draft the task (harmflow-app#177).
// ⌘+, ⌘−, and ⌘0 zoom the dashboard everywhere, and the level outlives a restart (harmflow-app#55). Picking a language
// in Settings switches the interface on screen at once, with no restart (harmflow-app#534), and so does picking a
// typeface (harmflow-app#486).
// A render error never leaves the window empty, and the interface tells the shell when it has painted (harmflow-app#96).
// A first launch opens in the system's language when it is official, and in en-US otherwise (harmflow-app#633).
// Notices the daemon held while no dashboard ran show as unread once it starts (harmflow-app#522).
// ⌘E hides and shows the Executions screen's aside, on that screen alone, and the choice outlives a restart
// (harmflow-app#505). A first task saved from first use, drafted or imported, brings first use back to its last step,
// whose button alone finishes onboarding and opens the Executions screen; one left unsaved brings it back to the
// first-task step (harmflow-app#809). First use, walked from a fresh installation with the daemon stopped, offers each
// of its steps and ends on the Executions screen with a first task (harmflow-app#626). A sidebar widget whose setting
// the daemon kept off stays hidden and unread when the app opens again (harmflow-app#1134).
import { EditorView } from "@codemirror/view";
import { readFileSync } from "node:fs";
import { join } from "node:path";
import { act, createElement } from "react";
import { flushSync } from "react-dom";
import { createRoot, type Root as ReactRoot } from "react-dom/client";
import { afterEach, beforeAll, beforeEach, describe, expect, it, vi, type MockInstance } from "vitest";
import { native } from "./api/native";
import type { GitHubRateLimit, Harness, LocalizedText, Settings, SystemGauges, Task, TaskSummary, Template, Tool } from "./api/types";
import { Root } from "./App";
import { rootOptions } from "./components/ErrorBoundary";
import { YamlEditor } from "./components/YamlEditor";
import i18n, { LANGUAGES, resources, type Language } from "./i18n";
import { actions, getState, patchStateForTests } from "./state/store";

// Which component throws during render; none unless a test says so.
const boom = vi.hoisted(() => ({ screen: false, sidebar: false }));

vi.mock("./screens/ExecutionsScreen", async (importOriginal) => {
  const original = await importOriginal<typeof import("./screens/ExecutionsScreen")>();
  const { createElement } = await import("react");
  return {
    ...original,
    ExecutionsScreen: (props: Parameters<typeof original.ExecutionsScreen>[0]) => {
      if (boom.screen) throw new Error("Boom in a screen");
      return createElement(original.ExecutionsScreen, props);
    },
  };
});

vi.mock("./components/Shell", async (importOriginal) => {
  const original = await importOriginal<typeof import("./components/Shell")>();
  const { createElement } = await import("react");
  return {
    ...original,
    Sidebar: (props: Parameters<typeof original.Sidebar>[0]) => {
      if (boom.sidebar) throw new Error("Boom in the sidebar");
      return createElement(original.Sidebar, props);
    },
  };
});

// The daemon answers the paths a test sets here, and nothing else, and keeps every request it was sent. An answer that
// is a function answers by the request's method, for a path two methods share.
const daemon = vi.hoisted(() => ({ answers: new Map<string, unknown>(), sent: [] as { method: string; path: string; body: unknown }[] }));

vi.mock("./api/transport", () => ({
  isTauri: () => false,
  EVENT_TYPES: [],
  transport: {
    mode: "http",
    request: async (method: string, path: string, body?: unknown) => {
      daemon.sent.push({ method, path, body });
      if (!daemon.answers.has(path)) return { status: 404, body: null };
      const answer = daemon.answers.get(path);
      return { status: 200, body: typeof answer === "function" ? answer(method) : answer };
    },
    requestText: async () => ({ status: 404, text: "" }),
    stream: () => () => {},
  },
}));

// No event stream or periodic refresh: each test sets the state it needs, unless it asks for the real start's fetches.
const sync = vi.hoisted(() => ({ real: false }));

vi.mock("./state/store", async (importOriginal) => {
  const original = await importOriginal<typeof import("./state/store")>();
  return { ...original, startSync: () => (sync.real ? original.startSync() : undefined) };
});

const settings: Settings = {
  language: "en-US",
  trayEnabled: true,
  keepTrayOnQuit: false,
  showRestrictionWarnings: true,
  showSystemWidget: true,
  showGitHubWidget: true,
  notificationLevel: "all",
  logRetentionDays: 30,
  theme: "harmflow-dark",
  autostart: { enabled: false, mechanism: "launchd" },
  pathVariables: {},
  allowedFolders: [],
  onboardingCompleted: true,
  quota: {},
  systemPrompt: "",
  harnessSandbox: false,
};

/** A template as GET /templates lists it, valid unless a test says otherwise. */
const template = (id: string, type: string, name: LocalizedText, valid = true): Template => ({
  id,
  source: "builtin",
  path: `/builtins/templates/${id}.yaml`,
  type,
  name,
  description: { "pt-BR": `Sobre ${name["pt-BR"]}`, "en-US": `About ${name["en-US"]}`, "es-ES": `Sobre ${name["es-ES"]}` },
  validation: { valid, errors: [], warnings: [] },
});

const templates: Template[] = [
  template("hf-general", "general", { "pt-BR": "Tarefa geral", "en-US": "General task", "es-ES": "Tarea general" }),
  template("hf-github-issues", "github", { "pt-BR": "Implementar issues do GitHub", "en-US": "Implement GitHub issues", "es-ES": "Implementar issues de GitHub" }),
  template("hf-script", "script", { "pt-BR": "Tarefa de script", "en-US": "Script task", "es-ES": "Tarea de script" }),
];

/** The document the daemon drafts from a template, named name. */
function draft(id: string, name: string, spec: Record<string, unknown>) {
  return { document: { apiVersion: "harmflow/v1alpha1", kind: "Task", metadata: { id, name }, spec: { enabled: true, ...spec } } };
}

const claudeCode = { preferred: { provider: "claude-code" } };

/** The daemon's drafts of the templates, in en-US. */
function answerDrafts() {
  daemon.answers.set("/templates/hf-general/draft", draft("general-task", "General task", { type: "general", harness: claudeCode }));
  daemon.answers.set(
    "/templates/hf-github-issues/draft",
    draft("implement-github-issues", "Implement GitHub issues", { type: "github", harness: claudeCode, github: { repositories: [{ baseBranch: "main" }] } }),
  );
  daemon.answers.set("/templates/hf-script/draft", draft("script-task", "Script task", { type: "script", script: {} }));
}

let root: ReactRoot | undefined;
let host: HTMLElement | undefined;

beforeAll(async () => {
  (globalThis as { IS_REACT_ACT_ENVIRONMENT?: boolean }).IS_REACT_ACT_ENVIRONMENT = true;
  await i18n.changeLanguage("en-US");
  dropSelectionChange();
});

/**
 * Drops selectionchange, which these tests never read. happy-dom fires it while the selection changes, where a browser
 * schedules it as a task (Selection API). CodeMirror writes the selection inside its own update and reads it back on
 * that event, so fired at once it re-enters the update, which throws "Calls to EditorView.update are not allowed while
 * an update is in progress" whenever the editor's focus timer runs more than 200 ms after the focus, as on a loaded CI
 * runner. Queued as a task instead, it never settles under happy-dom: each read is taken for a change and leads to
 * another write.
 */
function dropSelectionChange() {
  const dispatch = document.dispatchEvent.bind(document);
  document.dispatchEvent = (event: Event) => (event.type === "selectionchange" ? true : dispatch(event));
}

beforeEach(() => {
  localStorage.clear();
  patchStateForTests({
    settings,
    daemonRunning: true,
    connection: "connected",
    stats: {
      running: 2,
      queued: 0,
      completedToday: 0,
      failedToday: 0,
      noWorkToday: 0,
      outOfQuotaToday: 0,
      activity: { running: [], queued: [], completed: [], failed: [], noWork: [], outOfQuota: [] },
    },
    system: { cpuPercent: 12, memoryUsedBytes: 2.1e9, memoryTotalBytes: 16e9, diskUsedBytes: 48e9, diskTotalBytes: 500e9 },
    templates,
    // A new launch keeps nothing of History.
    history: undefined,
  });
  answerDrafts();
});

afterEach(() => {
  quit();
  daemon.answers.clear();
  daemon.sent.length = 0;
});

/** Mounts the interface as main.tsx does, with the same root options. */
async function launch(element = createElement(Root)) {
  host ??= document.body.appendChild(document.createElement("div"));
  root = createRoot(host, rootOptions);
  await act(async () => root!.render(element));
}

function quit() {
  act(() => root?.unmount());
  host?.remove();
  root = host = undefined;
}

const layout = () => host!.querySelector(".app")?.getAttribute("data-sidebar");
const sidebar = () => host!.querySelector<HTMLElement>(".sidebar")!;
const toggle = () => sidebar().querySelector<HTMLButtonElement>(".sidebar__toggle")!;
const navButton = (label: string) => [...sidebar().querySelectorAll<HTMLButtonElement>(".nav__item")].find((b) => b.textContent?.startsWith(label))!;
const contentOrCard = (label: string) => [...host!.querySelectorAll<HTMLButtonElement>(".onboarding button")].find((b) => b.textContent?.includes(label))!;
const tooltip = () => document.body.querySelector(".tooltip")?.textContent ?? null;
/** The first row title of the Executions screen's queue, the panel found by its heading. */
const firstQueued = () =>
  [...host!.querySelectorAll("section.panel")]
    .find((p) => p.querySelector(".panel__title")?.textContent?.startsWith("Execution queue"))
    ?.querySelector(".list-row__title")?.textContent;

/** Presses ⌘B (or the given keys) where focus is; returns whether the app took the key. */
async function press(target: EventTarget = document.activeElement ?? document.body, keys: KeyboardEventInit = {}): Promise<boolean> {
  const event = new KeyboardEvent("keydown", { key: "b", metaKey: true, bubbles: true, cancelable: true, ...keys });
  await act(async () => void target.dispatchEvent(event));
  return event.defaultPrevented;
}

describe("sidebar", () => {
  // System schedules is a screen of its own, after History, not a tab or filter of another: it reads the system's
  // schedules from the daemon as it opens, and no other screen reads them.
  it("opens System schedules from its own item, after History, which reads the daemon's system schedules", async () => {
    daemon.answers.set("/system-schedules", { readAt: "2026-10-20T08:00:00Z", sourcesPresent: true, hiddenCount: 0, entries: [], unreadable: [] });
    await launch();
    const items = [...sidebar().querySelectorAll(".nav__label")].map((l) => l.textContent);
    expect(items.indexOf("System schedules")).toBe(items.indexOf("History") + 1);
    for (const screen of ["Overview", "Executions", "Tasks", "History", "Settings"]) {
      await act(async () => navButton(screen).click());
    }
    expect(daemon.sent.filter((r) => r.path.startsWith("/system-schedules"))).toEqual([]);

    await act(async () => navButton("System schedules").click());
    await act(() => new Promise<void>((resolve) => setImmediate(resolve)));
    expect(host!.querySelector(".topbar__title")!.textContent).toBe("System schedules");
    expect(daemon.sent.filter((r) => r.path.startsWith("/system-schedules"))).toEqual([{ method: "GET", path: "/system-schedules", body: undefined }]);
    expect(host!.querySelector(".app__content")!.textContent).toContain("No system schedule with a time trigger.");
  });

  it("collapses to its icons with ⌘B and expands again, from a text field too", async () => {
    await launch();
    expect(layout()).toBe("expanded");
    expect(sidebar().textContent).toContain("Local agents, real results.");
    expect(sidebar().querySelectorAll('[role="meter"]')).toHaveLength(5); // GitHub's REST and GraphQL; CPU, RAM, and disk
    expect(sidebar().textContent).toMatch(/v\d/);

    expect(await press()).toBe(true);
    expect(layout()).toBe("collapsed");
    expect(sidebar().querySelector(".logo")).not.toBeNull();
    expect(sidebar().textContent).not.toContain("Local agents, real results.");
    expect(sidebar().querySelectorAll('[role="meter"]')).toHaveLength(0);
    expect(sidebar().textContent).not.toMatch(/v\d/);
    // Labels stay as accessible names, the active screen stays marked, and the running count stays as a badge.
    const executions = navButton("Executions");
    expect(executions.querySelector(".nav__label")!.className).toContain("sr-only");
    expect(executions.getAttribute("aria-current")).toBe("page");
    expect(executions.querySelector(".nav__badge")?.textContent).toBe("2");

    await act(async () => navButton("History").click());
    const search = host!.querySelector<HTMLInputElement>("input")!;
    search.focus();
    expect(await press(search)).toBe(true);
    expect(layout()).toBe("expanded");
    expect(navButton("History").querySelector(".nav__label")!.className).not.toContain("sr-only");
  });

  it("takes ⌘B from the YAML editor, whose keymap lets it through", async () => {
    await launch();
    const editorHost = host!.querySelector(".app__content")!.appendChild(document.createElement("div"));
    const editorRoot = createRoot(editorHost);
    await act(async () => editorRoot.render(<YamlEditor value={"name: Core\n"} onChange={() => {}} />));
    try {
      const content = editorHost.querySelector<HTMLElement>(".cm-content")!;
      content.focus();
      expect(await press(content)).toBe(true);
      expect(layout()).toBe("collapsed");
    } finally {
      act(() => editorRoot.unmount());
    }
  });

  it("toggles from its own control, whose tooltip names the shortcut", async () => {
    await launch();
    expect(toggle().getAttribute("aria-label")).toBe("Collapse sidebar");
    expect(toggle().getAttribute("aria-keyshortcuts")).toBe("Meta+B");
    await act(async () => void toggle().dispatchEvent(new MouseEvent("mouseover", { bubbles: true })));
    expect(tooltip()).toBe("Collapse sidebar⌘B");

    await act(async () => toggle().click());
    expect(layout()).toBe("collapsed");
    expect(toggle().getAttribute("aria-label")).toBe("Expand sidebar");
    expect(tooltip()).toBeNull(); // the layout moved under it

    await act(async () => toggle().focus());
    expect(tooltip()).toBe("Expand sidebar⌘B");
    await act(async () => toggle().click());
    expect(layout()).toBe("expanded");
  });

  it("names each collapsed icon and its shortcut in a tooltip on hover and on keyboard focus", async () => {
    await launch();
    await act(async () => void navButton("Tasks").dispatchEvent(new MouseEvent("mouseover", { bubbles: true })));
    expect(tooltip()).toBeNull(); // expanded, the label is in view

    await press();
    await act(async () => void navButton("Tasks").dispatchEvent(new MouseEvent("mouseover", { bubbles: true })));
    expect(tooltip()).toBe("Tasks⌘3");
    await act(async () => void navButton("Tasks").dispatchEvent(new MouseEvent("mouseout", { bubbles: true })));
    expect(tooltip()).toBeNull();

    await act(async () => navButton("Settings").focus());
    expect(tooltip()).toBe("Settings⌘6");
    await act(async () => navButton("Settings").blur());
    expect(tooltip()).toBeNull();
  });

  it("keeps the choice across a restart of the app", async () => {
    await launch();
    await press();
    expect(layout()).toBe("collapsed");
    quit();

    await launch();
    expect(layout()).toBe("collapsed");
    await press();
    quit();

    await launch();
    expect(layout()).toBe("expanded");
  });

  it("leaves ⌘B alone while a modal dialog is open, and on the onboarding screen", async () => {
    await launch();
    const newTask = [...host!.querySelectorAll<HTMLButtonElement>("button")].find((b) => b.textContent === "New task")!;
    await act(async () => newTask.click());
    expect(host!.querySelector('[aria-modal="true"]')).not.toBeNull();
    expect(await press()).toBe(false);
    expect(layout()).toBe("expanded");
    quit();

    patchStateForTests({ settings: { ...settings, onboardingCompleted: false } });
    await launch();
    expect(host!.querySelector(".sidebar")).toBeNull();
    expect(await press()).toBe(false);
    await act(async () => patchStateForTests({ settings }));
    expect(layout()).toBe("expanded");
  });

  it("takes ⌘B alone, not with another modifier or as a held key", async () => {
    await launch();
    expect(await press(undefined, { shiftKey: true })).toBe(false);
    expect(await press(undefined, { ctrlKey: true })).toBe(false);
    expect(await press(undefined, { repeat: true })).toBe(false);
    expect(await press(undefined, { metaKey: false })).toBe(false);
    expect(layout()).toBe("expanded");
  });

  it("shows no connection state, which the topbar shows alone", async () => {
    patchStateForTests({ connection: "disconnected" });
    try {
      await launch();
      expect(sidebar().textContent).not.toContain("Connection to the daemon lost");
      expect(sidebar().textContent).not.toContain("The connection to the daemon was lost");
      expect(host!.querySelector(".topbar")!.textContent).toContain("Connection to the daemon lost");
    } finally {
      await act(async () => patchStateForTests({ connection: "connected" }));
    }
  });
});

describe("executions aside", () => {
  const cmdE = { key: "e" };
  const aside = () => host!.querySelector(".screen__aside");
  const wide = () => !host!.querySelector(".screen")!.classList.contains("screen--with-aside");
  const stored = () => localStorage.getItem("harmflow.executionsAsideHidden");

  it("hides with ⌘E, the main column taking the full width, and shows again, from a text field too", async () => {
    await launch();
    expect(aside()).not.toBeNull();
    expect(wide()).toBe(false);

    expect(await press(undefined, cmdE)).toBe(true);
    expect(aside()).toBeNull();
    expect(wide()).toBe(true);
    expect(host!.querySelector(".screen__main")).not.toBeNull();
    expect(stored()).toBe("1");

    const field = host!.querySelector(".app__content")!.appendChild(document.createElement("input"));
    field.focus();
    expect(await press(field, cmdE)).toBe(true);
    expect(aside()).not.toBeNull();
    expect(wide()).toBe(false);
    expect(stored()).toBe("0");
  });

  it("takes ⌘E alone, not with another modifier or as a held key", async () => {
    await launch();
    expect(await press(undefined, { ...cmdE, shiftKey: true })).toBe(false);
    expect(await press(undefined, { ...cmdE, ctrlKey: true })).toBe(false);
    expect(await press(undefined, { ...cmdE, altKey: true })).toBe(false);
    expect(await press(undefined, { ...cmdE, repeat: true })).toBe(false);
    expect(await press(undefined, { ...cmdE, metaKey: false })).toBe(false);
    expect(aside()).not.toBeNull();
  });

  it("leaves ⌘E alone while a modal dialog is open, and on the onboarding screen", async () => {
    await launch();
    const newTask = [...host!.querySelectorAll<HTMLButtonElement>("button")].find((b) => b.textContent === "New task")!;
    await act(async () => newTask.click());
    expect(host!.querySelector('[aria-modal="true"]')).not.toBeNull();
    expect(await press(undefined, cmdE)).toBe(false);
    expect(aside()).not.toBeNull();
    quit();

    patchStateForTests({ settings: { ...settings, onboardingCompleted: false } });
    await launch();
    expect(host!.querySelector(".sidebar")).toBeNull();
    expect(await press(undefined, cmdE)).toBe(false);
    await act(async () => patchStateForTests({ settings }));
    expect(aside()).not.toBeNull();
  });

  it("does nothing on another screen, and leaves the saved state as it was", async () => {
    await launch();
    await press(undefined, cmdE);
    expect(stored()).toBe("1");

    await act(async () => navButton("History").click());
    expect(await press(undefined, cmdE)).toBe(false);
    expect(stored()).toBe("1");
    await act(async () => navButton("Tasks").click());
    expect(await press(undefined, cmdE)).toBe(false);
    expect(stored()).toBe("1");

    await act(async () => navButton("Executions").click());
    expect(aside()).toBeNull();
    expect(await press(undefined, cmdE)).toBe(true);
    expect(aside()).not.toBeNull();
  });

  it("keeps the choice across a restart of the app", async () => {
    await launch();
    await press(undefined, cmdE);
    expect(aside()).toBeNull();
    quit();

    await launch();
    expect(aside()).toBeNull();
    expect(wide()).toBe(true);
    await press(undefined, cmdE);
    quit();

    await launch();
    expect(aside()).not.toBeNull();
  });

  it("shows the aside when the saved value is missing or unreadable", async () => {
    localStorage.setItem("harmflow.executionsAsideHidden", "yes");
    await launch();
    expect(aside()).not.toBeNull();
  });
});

describe("new task", () => {
  const cmdN = { key: "n" };
  const pickers = () => host!.querySelectorAll('[role="dialog"]').length;
  const title = () => host!.querySelector(".topbar__title")!.textContent;
  const newTaskButton = () => host!.querySelector<HTMLButtonElement>('.topbar__actions button[aria-keyshortcuts="Meta+N"]')!;
  const pick = (label: string) =>
    act(async () => [...host!.querySelectorAll<HTMLButtonElement>(".template")].find((b) => b.textContent?.includes(label))!.click());

  it("opens the template picker with ⌘N on every screen, from a text field too", async () => {
    await launch();
    for (const screen of ["Overview", "Executions", "Tasks", "History", "System schedules", "Settings"]) {
      await act(async () => navButton(screen).click());
      expect(await press(undefined, cmdN)).toBe(true);
      expect(pickers()).toBe(1);
      expect(host!.querySelector('[role="dialog"] h2')!.textContent).toBe("New task");
      await act(async () => void window.dispatchEvent(new KeyboardEvent("keydown", { key: "Escape" })));
      expect(pickers()).toBe(0);
    }

    await act(async () => navButton("History").click());
    const search = host!.querySelector<HTMLInputElement>(".app__content input")!;
    search.focus();
    expect(await press(search, cmdN)).toBe(true);
    expect(pickers()).toBe(1);
  });

  it("opens the new task's editor when a template is picked, as the topbar's button does", async () => {
    await launch();
    await press(undefined, cmdN);
    await pick("General task");
    expect(pickers()).toBe(0);
    expect(title()).toBe("Tasks");
    expect([...host!.querySelectorAll<HTMLInputElement>("input")].some((i) => i.value === "General task")).toBe(true);
  });

  const labels = () => [...host!.querySelectorAll(".template strong")].map((n) => n.textContent);
  const offered = ["General task", "Implement GitHub issues", "Script task"];
  const escape = () => act(async () => void window.dispatchEvent(new KeyboardEvent("keydown", { key: "Escape" })));
  const contentButton = (label: string) =>
    [...host!.querySelectorAll<HTMLButtonElement>(".app__content button")].find((b) => b.textContent?.includes(label))!;

  it("offers the daemon's valid templates, in its order, from the topbar, the Tasks screen, and the Overview's empty state", async () => {
    const broken = template("hf-broken", "general", { "pt-BR": "Quebrado", "en-US": "Broken", "es-ES": "Roto" }, false);
    patchStateForTests({ templates: [templates[0], broken, templates[1], templates[2]], tasks: [], tasksLoaded: true });
    await launch();
    await act(async () => newTaskButton().click());
    expect(labels()).toEqual(offered);
    expect(host!.querySelector(".template")!.textContent).toContain("About General task");
    await escape();

    await act(async () => navButton("Tasks").click());
    await act(async () => contentButton("New task").click());
    expect(labels()).toEqual(offered);
    await escape();

    await act(async () => navButton("Overview").click());
    await act(async () => contentButton("Create your first task").click());
    expect(labels()).toEqual(offered);
  });

  it("searches the catalog, filters it by source and type, and names what a template needs while still offering it", async () => {
    const needy: Template = {
      ...templates[1],
      needs: { harness: "codex", harnessReady: false, missing: [{ kind: "agent", name: "review-agent" }, { kind: "skill", name: "review-notes" }] },
    };
    const ready: Template = { ...templates[0], needs: { harness: "claude-code", harnessReady: true, missing: [] } };
    patchStateForTests({ templates: [ready, needy, templates[2]] });
    await launch();
    await act(async () => newTaskButton().click());
    expect(labels()).toEqual(offered);
    const card = (label: string) => [...host!.querySelectorAll(".template")].find((b) => b.textContent?.includes(label))!;
    expect([...card("Implement GitHub issues").querySelectorAll(".template__needs li")].map((n) => n.textContent)).toEqual([
      "Codex is not ready",
      "Agent not found: review-agent",
      "Skill not found: review-notes",
    ]);
    expect(card("General task").querySelector(".template__needs")).toBeNull();
    expect(card("General task").querySelector(".template__meta")!.textContent).toBe("General · Built-in");

    const dialog = host!.querySelector('[role="dialog"]')!;
    const search = dialog.querySelector<HTMLInputElement>('input[type="search"]')!;
    const select = (name: string) => dialog.querySelector<HTMLSelectElement>(`select[aria-label="${name}"]`)!;
    const typeIn = (value: string) =>
      act(async () => {
        Object.getOwnPropertyDescriptor(HTMLInputElement.prototype, "value")!.set!.call(search, value);
        search.dispatchEvent(new Event("input", { bubbles: true }));
      });
    const choose = (name: string, value: string) =>
      act(async () => {
        Object.getOwnPropertyDescriptor(HTMLSelectElement.prototype, "value")!.set!.call(select(name), value);
        select(name).dispatchEvent(new Event("change", { bubbles: true }));
      });

    await typeIn("github");
    expect(labels()).toEqual(["Implement GitHub issues"]);
    await typeIn("TASK");
    expect(labels()).toEqual(["General task", "Script task"]);
    await choose("Type", "script");
    expect(labels()).toEqual(["Script task"]);
    await choose("Source", "user");
    expect(labels()).toEqual([]);
    expect(dialog.textContent).toContain("No template matches the search and filters.");
    await choose("Source", "builtin");
    await choose("Type", "");
    await typeIn("");
    expect(labels()).toEqual(offered);

    await pick("Implement GitHub issues");
    expect(title()).toBe("Tasks");
    expect(daemon.sent.filter((r) => r.path.endsWith("/draft"))).toEqual([
      { method: "POST", path: "/templates/hf-github-issues/draft", body: { language: "en-US" } },
    ]);
  });

  it("offers the same templates in onboarding, and its pick opens the task the daemon drafts", async () => {
    patchStateForTests({ settings: { ...settings, onboardingCompleted: false } });
    await launch();
    for (let step = 1; step < 4; step++) await act(async () => contentOrCard("Next").click());
    expect(labels()).toEqual(offered);
    await pick("Script task");
    expect(title()).toBe("Tasks");
    expect([...host!.querySelectorAll<HTMLInputElement>("input")].some((i) => i.value === "Script task")).toBe(true);
    expect(daemon.sent.filter((r) => r.path.endsWith("/draft"))).toEqual([
      { method: "POST", path: "/templates/hf-script/draft", body: { language: "en-US" } },
    ]);
  });

  describe("first use's first task", () => {
    const summary: TaskSummary = { id: "script-task", name: "Script task", type: "script", enabled: true, revision: "r1", harness: "", warnings: [] };
    const document = { apiVersion: "harmflow/v1alpha1", kind: "Task", metadata: { id: "script-task", name: "Script task" }, spec: { type: "script" } };
    const saved = { ...summary, document, effective: document, yaml: "", path: "script-task.yaml" } satisfies Task;

    const step = () => host!.querySelector(".onboarding__header .mono")?.textContent ?? null;
    const completions = () => daemon.sent.filter((r) => r.method === "PATCH" && r.path === "/settings").map((r) => r.body);
    const dialogButton = (label: string) => [...host!.querySelectorAll<HTMLButtonElement>('[role="dialog"] button')].find((b) => b.textContent === label)!;
    const editorButton = (label: string) => [...host!.querySelectorAll<HTMLButtonElement>(".editor button")].find((b) => b.textContent === label)!;
    /** Lets a save or an import that was answered reach the screen. */
    const settle = () => act(() => new Promise<void>((resolve) => setImmediate(resolve)));
    const click = async (target: HTMLElement) => {
      await act(async () => target.click());
      await settle();
    };

    /** Walks first use to its first-task step, checking autostart on the way when asked. */
    async function firstTaskStep(autostart = false) {
      patchStateForTests({ settings: { ...settings, onboardingCompleted: false } });
      daemon.answers.set("/settings", { ...settings, onboardingCompleted: true });
      await launch();
      for (let at = 1; at < 4; at++) {
        if (at === 3 && autostart) await act(async () => host!.querySelector<HTMLInputElement>('.onboarding input[type="checkbox"]')!.click());
        await act(async () => contentOrCard("Next").click());
      }
      expect(step()).toBe("Step 4 of 5");
    }

    /** Finishes first use with its last step's button. */
    async function finish() {
      expect(step()).toBe("Step 5 of 5");
      await click(contentOrCard("Go to live executions"));
      expect(host!.querySelector(".onboarding")).toBeNull();
      expect(title()).toBe("Live executions");
    }

    it("comes back to its last step once a task drafted from a template is saved, the autostart choice kept", async () => {
      await firstTaskStep(true);
      daemon.answers.set("/tasks", (method: string) => (method === "POST" ? saved : [summary]));
      await pick("Script task");
      expect(title()).toBe("Tasks");
      await click(host!.querySelector<HTMLButtonElement>('.editor button[aria-keyshortcuts="Meta+S"]')!);
      expect(daemon.sent.filter((r) => r.method === "POST" && r.path === "/tasks")).toHaveLength(1);
      expect(host!.querySelector(".editor")).toBeNull();
      expect(completions()).toEqual([]); // the save finishes nothing
      // The daemon schedules the saved task; the Executions screen shows it once first use finishes.
      daemon.answers.set("/queue", { waiting: [], upcoming: [{ taskId: "script-task", taskName: "Script task", nextFireAt: "2099-01-01T10:00:00Z" }], workItems: [] });
      await finish();
      expect(completions()).toEqual([{ onboardingCompleted: true, autostart: true }]);
      expect(getState().tasks).toEqual([summary]);
      expect(firstQueued()).toBe("Script task");
    });

    it("comes back to its last step once a task is imported", async () => {
      await firstTaskStep();
      const general = { ...document, spec: { type: "general" } };
      daemon.answers.set("/tasks/validate", { valid: true, errors: [], warnings: [], document: general });
      daemon.answers.set("/tasks/import", { ...saved, type: "general", document: general, effective: general });
      daemon.answers.set("/tasks", [summary]);
      await click(contentOrCard("Import"));
      expect(title()).toBe("Tasks");
      const yaml = host!.querySelector<HTMLTextAreaElement>('[role="dialog"] textarea')!;
      const setValue = Object.getOwnPropertyDescriptor(HTMLTextAreaElement.prototype, "value")!.set!;
      await act(async () => {
        setValue.call(yaml, "metadata:\n  name: Script task\n");
        yaml.dispatchEvent(new Event("input", { bubbles: true }));
      });
      await click(dialogButton("Import"));
      expect(daemon.sent.filter((r) => r.path === "/tasks/import")).toHaveLength(1);
      expect(host!.querySelector('[role="dialog"]')).toBeNull();
      expect(completions()).toEqual([]);
      // The imported task has a schedule; the Executions screen lists it once first use finishes.
      daemon.answers.set("/queue", { waiting: [], upcoming: [{ taskId: "script-task", taskName: "Script task", nextFireAt: "2099-01-01T10:00:00Z" }], workItems: [] });
      await finish();
      expect(completions()).toEqual([{ onboardingCompleted: true }]);
      expect(getState().tasks).toEqual([summary]);
      expect(firstQueued()).toBe("Script task");
    });

    it("comes back to the first-task step when the editor or the import dialog is left unsaved, and Later still leads on", async () => {
      await firstTaskStep();
      await pick("General task");
      await click(editorButton("Close"));
      expect(step()).toBe("Step 4 of 5");

      await pick("General task");
      expect(title()).toBe("Tasks");
      await click(navButton("History"));
      expect(step()).toBe("Step 4 of 5");

      await click(contentOrCard("Import"));
      await click(dialogButton("Cancel"));
      expect(step()).toBe("Step 4 of 5");
      expect(daemon.sent.filter((r) => r.method === "POST" && r.path === "/tasks")).toEqual([]);
      expect(completions()).toEqual([]);

      await act(async () => contentOrCard("Later").click());
      await finish();
      expect(completions()).toEqual([{ onboardingCompleted: true }]);
    });
  });

  it("names the templates in the interface's language, switching with it, and has the task drafted in that language", async () => {
    await launch();
    await act(async () => newTaskButton().click());
    expect(labels()).toEqual(offered);
    await act(async () => void i18n.changeLanguage("pt-BR"));
    try {
      expect(labels()).toEqual(["Tarefa geral", "Implementar issues do GitHub", "Tarefa de script"]);
      expect(host!.querySelector(".template")!.textContent).toContain("Sobre Tarefa geral");
      await pick("Tarefa geral");
      expect(daemon.sent.filter((r) => r.path.endsWith("/draft"))).toEqual([
        { method: "POST", path: "/templates/hf-general/draft", body: { language: "pt-BR" } },
      ]);
    } finally {
      await act(async () => void i18n.changeLanguage("en-US"));
    }
  });

  it("loads the templates from the daemon", async () => {
    patchStateForTests({ templates: undefined });
    daemon.answers.set("/templates", [templates[2]]);
    await act(async () => actions.refreshTemplates());
    expect(getState().templates).toEqual([templates[2]]);
    await launch();
    await act(async () => newTaskButton().click());
    expect(labels()).toEqual(["Script task"]);
  });

  it("says when the daemon offers no template, and goes back to the list when a draft fails", async () => {
    patchStateForTests({ templates: [] });
    await launch();
    await act(async () => newTaskButton().click());
    expect(labels()).toEqual([]);
    expect(host!.querySelector('[role="dialog"]')!.textContent).toContain("HarmFlow found no templates to start a task from.");
    await escape();

    patchStateForTests({ templates });
    daemon.answers.delete("/templates/hf-general/draft");
    await act(async () => newTaskButton().click());
    await pick("General task");
    expect(title()).toBe("Tasks");
    expect(host!.querySelector(".editor")).toBeNull();
  });

  it("takes ⌘N from the YAML editor, whose keymap lets it through", async () => {
    await launch();
    const editorHost = host!.querySelector(".app__content")!.appendChild(document.createElement("div"));
    const editorRoot = createRoot(editorHost);
    await act(async () => editorRoot.render(<YamlEditor value={"name: Core\n"} onChange={() => {}} />));
    try {
      const content = editorHost.querySelector<HTMLElement>(".cm-content")!;
      content.focus();
      expect(await press(content, cmdN)).toBe(true);
      expect(pickers()).toBe(1);
    } finally {
      act(() => editorRoot.unmount());
    }
  });

  it("leaves ⌘N alone while a modal dialog is open, the picker included, and on the onboarding screen", async () => {
    await launch();
    await act(async () => newTaskButton().click());
    expect(pickers()).toBe(1);
    expect(await press(undefined, cmdN)).toBe(false);
    expect(pickers()).toBe(1);
    quit();

    patchStateForTests({ settings: { ...settings, onboardingCompleted: false } });
    await launch();
    expect(host!.querySelector(".sidebar")).toBeNull();
    expect(await press(undefined, cmdN)).toBe(false);
    expect(pickers()).toBe(0);
    await act(async () => patchStateForTests({ settings }));
    expect(pickers()).toBe(0);
  });

  it("takes ⌘N alone, not with another modifier or as a held key", async () => {
    await launch();
    expect(await press(undefined, { ...cmdN, shiftKey: true })).toBe(false);
    expect(await press(undefined, { ...cmdN, altKey: true })).toBe(false);
    expect(await press(undefined, { ...cmdN, ctrlKey: true })).toBe(false);
    expect(await press(undefined, { ...cmdN, repeat: true })).toBe(false);
    expect(await press(undefined, { ...cmdN, metaKey: false })).toBe(false);
    expect(pickers()).toBe(0);
  });

  it("names ⌘N in the topbar button's tooltip, in each language", async () => {
    await launch();
    for (const [language, label] of [
      ["en-US", "New task"],
      ["pt-BR", "Nova tarefa"],
      ["es-ES", "Nueva tarea"],
    ]) {
      await act(async () => void i18n.changeLanguage(language));
      await act(async () => void newTaskButton().dispatchEvent(new MouseEvent("mouseover", { bubbles: true })));
      expect(tooltip()).toBe(`${label}⌘N`);
      await act(async () => void newTaskButton().dispatchEvent(new MouseEvent("mouseout", { bubbles: true })));
      expect(tooltip()).toBeNull();
    }
    await act(async () => void i18n.changeLanguage("en-US"));

    await act(async () => newTaskButton().focus());
    expect(tooltip()).toBe("New task⌘N");
    await act(async () => newTaskButton().click());
    expect(tooltip()).toBeNull(); // the picker covers the button
  });
});

describe("screen shortcuts", () => {
  const screens = ["Overview", "Executions", "Tasks", "History", "System schedules", "Settings"];
  const digit = (n: number) => ({ key: String(n) });
  const current = () => sidebar().querySelector('.nav__item[aria-current="page"] .nav__label')?.textContent;
  const editor = () => host!.querySelector(".editor");
  const openSection = () => host!.querySelector(".settings__title")?.textContent ?? null;
  const newTaskButton = () => host!.querySelector<HTMLButtonElement>('.topbar__actions button[aria-keyshortcuts="Meta+N"]')!;
  const pick = (label: string) =>
    act(async () => [...host!.querySelectorAll<HTMLButtonElement>(".template")].find((b) => b.textContent?.includes(label))!.click());

  it("opens the sidebar's screens in its order with ⌘1 to ⌘6, from every screen and from a text field", async () => {
    await launch();
    for (const from of screens) {
      for (const [index, to] of screens.entries()) {
        await act(async () => navButton(from).click());
        expect(await press(undefined, digit(index + 1))).toBe(true);
        expect(current()).toBe(to);
      }
    }

    await act(async () => navButton("History").click());
    const search = host!.querySelector<HTMLInputElement>("input")!;
    search.focus();
    expect(await press(search, digit(3))).toBe(true);
    expect(current()).toBe("Tasks");
  });

  it("takes the keys from the YAML editor, whose keymap lets them through", async () => {
    await launch();
    const editorHost = host!.querySelector(".app__content")!.appendChild(document.createElement("div"));
    const editorRoot = createRoot(editorHost);
    await act(async () => editorRoot.render(<YamlEditor value={"name: Core\n"} onChange={() => {}} />));
    try {
      const content = editorHost.querySelector<HTMLElement>(".cm-content")!;
      for (const [index, to] of screens.entries()) {
        content.focus();
        expect(await press(content, digit(index + 1))).toBe(true);
        expect(current()).toBe(to);
      }
    } finally {
      act(() => editorRoot.unmount());
    }
  });

  it("names each item's key, Meta and its digit from 1, as the sidebar orders them", async () => {
    await launch();
    expect([...sidebar().querySelectorAll(".nav__item")].map((b) => b.getAttribute("aria-keyshortcuts"))).toEqual([
      "Meta+1",
      "Meta+2",
      "Meta+3",
      "Meta+4",
      "Meta+5",
      "Meta+6",
    ]);
  });

  it("opens Settings with ⌘6 as ⌘, does, on the section last open", async () => {
    await launch();
    expect(await press(undefined, digit(6))).toBe(true);
    expect(openSection()).toBe("General");
    await act(async () => [...host!.querySelectorAll<HTMLButtonElement>(".settings-nav__item")].find((b) => b.textContent === "Storage")!.click());

    await press(undefined, digit(4));
    expect(await press(undefined, digit(6))).toBe(true);
    expect(current()).toBe("Settings");
    expect(openSection()).toBe("Storage");

    await press(undefined, digit(4));
    await act(async () => actions.navigate({ screen: "settings" }));
    expect(current()).toBe("Settings");
    expect(openSection()).toBe("Storage");
  });

  it("shows the Tasks list with ⌘3 from a task's editor, and the key of the open screen changes nothing", async () => {
    await launch();
    await act(async () => newTaskButton().click());
    await pick("General task");
    expect(editor()).not.toBeNull();
    expect(await press(undefined, digit(3))).toBe(true);
    expect(current()).toBe("Tasks");
    expect(editor()).toBeNull();

    await press(undefined, digit(4));
    const search = host!.querySelector<HTMLInputElement>("input")!;
    expect(await press(undefined, digit(4))).toBe(true);
    expect(current()).toBe("History");
    expect(host!.querySelector("input")).toBe(search); // the screen was not mounted again
  });

  it("asks before leaving an editor with unsaved changes, stays on Cancel, and leaves on Discard", async () => {
    const confirm = vi.spyOn(native, "confirm");
    try {
      await launch();
      await act(async () => newTaskButton().click());
      await pick("General task");
      const name = host!.querySelector<HTMLInputElement>(".editor input")!;
      const setValue = Object.getOwnPropertyDescriptor(HTMLInputElement.prototype, "value")!.set!;
      await act(async () => {
        setValue.call(name, "Release notes");
        name.dispatchEvent(new Event("input", { bubbles: true }));
      });
      const settle = () => act(() => new Promise<void>((resolve) => setImmediate(resolve)));

      confirm.mockResolvedValue(false);
      expect(await press(name, digit(2))).toBe(true);
      await settle();
      expect(confirm).toHaveBeenLastCalledWith("Leaving the editor discards the changes that were not saved.", "Discard unsaved changes?", "Discard", "Cancel");
      expect(current()).toBe("Tasks");
      expect(host!.querySelector<HTMLInputElement>(".editor input")!.value).toBe("Release notes");

      confirm.mockResolvedValue(true);
      expect(await press(undefined, digit(2))).toBe(true);
      await settle();
      expect(confirm).toHaveBeenCalledTimes(2);
      expect(current()).toBe("Executions");
      expect(editor()).toBeNull();
    } finally {
      confirm.mockRestore();
    }
  });

  it("does nothing while a modal dialog is open, on the onboarding screen, or on the daemon-down screen", async () => {
    await launch();
    await act(async () => newTaskButton().click());
    expect(host!.querySelector('[aria-modal="true"]')).not.toBeNull();
    expect(await press(undefined, digit(3))).toBe(false);
    expect(current()).toBe("Executions");
    quit();

    patchStateForTests({ settings: { ...settings, onboardingCompleted: false } });
    await launch();
    expect(host!.querySelector(".sidebar")).toBeNull();
    expect(await press(undefined, digit(3))).toBe(false);
    await act(async () => patchStateForTests({ settings }));
    expect(current()).toBe("Executions");
    quit();

    native.available = true;
    localStorage.setItem("harmflow.onboarded", "1");
    patchStateForTests({ daemonRunning: false });
    try {
      await launch();
      expect(host!.querySelector(".daemon-down")).not.toBeNull();
      expect(await press(undefined, digit(3))).toBe(false);
      await act(async () => patchStateForTests({ daemonRunning: true }));
      expect(current()).toBe("Executions");
    } finally {
      native.available = false;
    }
  });

  it("takes ⌘ and a digit alone, not with another modifier or as a held key, and no digit past the last item", async () => {
    await launch();
    expect(await press(undefined, { ...digit(3), shiftKey: true })).toBe(false);
    expect(await press(undefined, { ...digit(3), altKey: true })).toBe(false);
    expect(await press(undefined, { ...digit(3), ctrlKey: true })).toBe(false);
    expect(await press(undefined, { ...digit(3), repeat: true })).toBe(false);
    expect(await press(undefined, { ...digit(3), metaKey: false })).toBe(false);
    for (const n of [7, 8, 9]) expect(await press(undefined, digit(n))).toBe(false);
    expect(current()).toBe("Executions");
  });

  it("names its key in the collapsed sidebar's tooltip, in each language, and the expanded sidebar shows none", async () => {
    await launch();
    await act(async () => void navButton("History").dispatchEvent(new MouseEvent("mouseover", { bubbles: true })));
    expect(tooltip()).toBeNull();
    await press();
    for (const language of LANGUAGES) {
      await act(async () => void i18n.changeLanguage(language));
      const text = resources[language].translation.nav;
      for (const [index, key] of (["overview", "executions", "tasks", "history", "systemSchedules", "settings"] as const).entries()) {
        const item = sidebar().querySelectorAll<HTMLButtonElement>(".nav__item")[index];
        await act(async () => void item.dispatchEvent(new MouseEvent("mouseover", { bubbles: true })));
        expect(tooltip()).toBe(`${text[key]}⌘${index + 1}`);
        await act(async () => void item.dispatchEvent(new MouseEvent("mouseout", { bubbles: true })));
      }
    }
    await act(async () => void i18n.changeLanguage("en-US"));
  });
});

// The app menu's Settings… (⌘,) reaches the interface as a navigation to the Settings screen.
describe("settings from the app menu", () => {
  const title = () => host!.querySelector(".topbar__title")!.textContent;
  const fromMenu = () => act(async () => actions.navigate({ screen: "settings" }));

  it("opens Settings from every screen, as the sidebar's Settings item does", async () => {
    await launch();
    for (const screen of ["Overview", "Executions", "Tasks", "History"]) {
      await act(async () => navButton(screen).click());
      await fromMenu();
      expect(title()).toBe("Settings");
      expect(navButton("Settings").getAttribute("aria-current")).toBe("page");
    }
    expect(getState().navigation).toBeUndefined();
  });

  it("does nothing over an open modal dialog, and the target it ignored never fires later", async () => {
    await launch();
    await act(async () => [...host!.querySelectorAll<HTMLButtonElement>("button")].find((b) => b.textContent === "New task")!.click());
    expect(host!.querySelector('[aria-modal="true"]')).not.toBeNull();
    await fromMenu();
    expect(title()).toBe("Live executions");
    expect(getState().navigation).toBeUndefined();

    await act(async () => void window.dispatchEvent(new KeyboardEvent("keydown", { key: "Escape" })));
    expect(host!.querySelector('[aria-modal="true"]')).toBeNull();
    expect(title()).toBe("Live executions");
  });

  it("does nothing on the onboarding screen, and nothing once the shell returns", async () => {
    patchStateForTests({ settings: { ...settings, onboardingCompleted: false } });
    await launch();
    expect(host!.querySelector(".sidebar")).toBeNull();
    await fromMenu();
    await act(async () => patchStateForTests({ settings }));
    expect(title()).toBe("Live executions");
  });

  it("does nothing on the daemon-down screen, and nothing once the daemon is back", async () => {
    // The screen shows inside the desktop shell alone.
    native.available = true;
    localStorage.setItem("harmflow.onboarded", "1");
    patchStateForTests({ daemonRunning: false });
    try {
      await launch();
      expect(host!.querySelector(".daemon-down")).not.toBeNull();
      await fromMenu();
      await act(async () => patchStateForTests({ daemonRunning: true }));
      expect(title()).toBe("Live executions");
    } finally {
      native.available = false;
    }
  });

  it("sends the shell the item's text in the interface's language, again when the language changes", async () => {
    const labels = vi.spyOn(native, "setTrayLabels");
    try {
      await launch();
      expect(labels.mock.lastCall?.[0].settings).toBe("Settings…");
      for (const [language, label] of [
        ["pt-BR", "Configurações…"],
        ["es-ES", "Ajustes…"],
      ]) {
        await act(async () => void i18n.changeLanguage(language));
        expect(labels.mock.lastCall?.[0].settings).toBe(label);
      }
    } finally {
      await act(async () => void i18n.changeLanguage("en-US"));
      labels.mockRestore();
    }
  });

  it("sends the shell both forms of the stop's question, each with its count left for the shell to fill, and its buttons", async () => {
    const labels = vi.spyOn(native, "setTrayLabels");
    try {
      await launch();
      const sent = labels.mock.lastCall?.[0];
      expect(sent?.stopChoiceRunning_one).toBe(
        "{{count}} execution is running. Wait for it to finish, and the daemon stops then, within 30 minutes at most; or cancel it now, and it will be recorded as interrupted.",
      );
      expect(sent?.stopChoiceRunning_other).toBe(
        "{{count}} executions are running. Wait for them to finish, and the daemon stops then, within 30 minutes at most; or cancel them now, and they will be recorded as interrupted.",
      );
      expect([sent?.stopWait_one, sent?.stopWait_other]).toEqual(["Wait for it", "Wait for them"]);
      expect([sent?.stopCancelRunning_one, sent?.stopCancelRunning_other]).toEqual(["Cancel it", "Cancel them"]);
    } finally {
      labels.mockRestore();
    }
  });

  it("sends the shell the daemon item's start, its not-answering and starting texts, and a failed start's message, in each language", async () => {
    const labels = vi.spyOn(native, "setTrayLabels");
    try {
      await launch();
      for (const [language, start, notAnswering, starting, startFailed] of [
        ["en-US", "Start daemon", "Not answering", "Daemon starting", "The daemon did not start: {{message}}"],
        ["pt-BR", "Iniciar o daemon", "Sem resposta", "Daemon iniciando", "O daemon não iniciou: {{message}}"],
        ["es-ES", "Iniciar el daemon", "Sin respuesta", "Daemon iniciándose", "El daemon no se inició: {{message}}"],
      ]) {
        await act(async () => void i18n.changeLanguage(language));
        const sent = labels.mock.lastCall?.[0];
        expect([sent?.start, sent?.notAnswering, sent?.starting, sent?.startFailed]).toEqual([
          start,
          notAnswering,
          starting,
          startFailed,
        ]);
        expect(sent?.startFailedTitle).toBe(i18n.t("daemonDown.title"));
      }
    } finally {
      await act(async () => void i18n.changeLanguage("en-US"));
      labels.mockRestore();
    }
  });
});

// The Help menu's Keyboard Shortcuts reaches the interface as a navigation to Settings, on its Shortcuts section, under
// the rules Settings… follows.
describe("keyboard shortcuts from the Help menu", () => {
  const title = () => host!.querySelector(".topbar__title")!.textContent;
  const open = () => host!.querySelector(".settings__title")?.textContent ?? null;
  const breadcrumb = () => host!.querySelector(".breadcrumb")!.textContent;
  const fromMenu = () => act(async () => actions.navigate({ screen: "settings", section: "shortcuts" }));

  it("opens Settings on Shortcuts from every screen, and from another section of Settings", async () => {
    await launch();
    for (const screen of ["Overview", "Executions", "Tasks", "History", "System schedules", "Settings"]) {
      await act(async () => navButton(screen).click());
      await fromMenu();
      expect(title()).toBe("Settings");
      expect(open()).toBe("Shortcuts");
      expect(breadcrumb()).toContain("shortcuts");
    }
    expect(getState().navigation).toBeUndefined();
  });

  it("does nothing over an open modal dialog, and the target it ignored never fires later", async () => {
    await launch();
    await act(async () => [...host!.querySelectorAll<HTMLButtonElement>("button")].find((b) => b.textContent === "New task")!.click());
    await fromMenu();
    expect(title()).toBe("Live executions");
    expect(getState().navigation).toBeUndefined();

    await act(async () => void window.dispatchEvent(new KeyboardEvent("keydown", { key: "Escape" })));
    expect(host!.querySelector('[aria-modal="true"]')).toBeNull();
    expect(title()).toBe("Live executions");
  });

  it("does nothing on the onboarding screen, and nothing once the shell returns", async () => {
    patchStateForTests({ settings: { ...settings, onboardingCompleted: false } });
    await launch();
    await fromMenu();
    await act(async () => patchStateForTests({ settings }));
    expect(title()).toBe("Live executions");
  });

  it("does nothing on the daemon-down screen, and nothing once the daemon is back", async () => {
    native.available = true;
    localStorage.setItem("harmflow.onboarded", "1");
    patchStateForTests({ daemonRunning: false });
    try {
      await launch();
      expect(host!.querySelector(".daemon-down")).not.toBeNull();
      await fromMenu();
      await act(async () => patchStateForTests({ daemonRunning: true }));
      expect(title()).toBe("Live executions");
    } finally {
      native.available = false;
    }
  });

  it("sends the shell the item's text in the interface's language, with no ellipsis, again when the language changes", async () => {
    const labels = vi.spyOn(native, "setTrayLabels");
    try {
      await launch();
      expect(labels.mock.lastCall?.[0].shortcuts).toBe("Keyboard Shortcuts");
      for (const [language, label] of [
        ["pt-BR", "Atalhos de teclado"],
        ["es-ES", "Atajos de teclado"],
      ]) {
        await act(async () => void i18n.changeLanguage(language));
        expect(labels.mock.lastCall?.[0].shortcuts).toBe(label);
      }
    } finally {
      await act(async () => void i18n.changeLanguage("en-US"));
      labels.mockRestore();
    }
  });
});

// Settings shows one section at a time, picked from its list (harmflow-app#251).
describe("settings sections", () => {
  const title = () => host!.querySelector(".topbar__title")!.textContent;
  const breadcrumb = () => host!.querySelector(".breadcrumb")!.textContent;
  const open = () => host!.querySelector(".settings__title")?.textContent ?? null;
  const item = (name: string) => [...host!.querySelectorAll<HTMLButtonElement>(".settings-nav__item")].find((b) => b.textContent === name)!;

  it("opens a section from the list, marks it, and names it in the breadcrumb", async () => {
    await launch();
    await act(async () => navButton("Settings").click());
    expect(open()).toBe("General");
    expect(breadcrumb()).toBe(">_ settings / general");

    await act(async () => item("Storage").click());
    expect(title()).toBe("Settings");
    expect(open()).toBe("Storage");
    expect(breadcrumb()).toBe(">_ settings / storage");
    expect(item("Storage").getAttribute("aria-current")).toBe("page");
    expect(item("General").getAttribute("aria-current")).toBeNull();
    expect([...host!.querySelectorAll(".settings__section .panel__title")].map((h) => h.textContent)).toEqual(["Logs", "Workspaces", "Directories"]);

    await act(async () => item("AI tools").click());
    expect(breadcrumb()).toBe(">_ settings / ai tools");
    await act(async () => void i18n.changeLanguage("pt-BR"));
    try {
      expect(breadcrumb()).toBe(">_ configurações / ferramentas de ia");
    } finally {
      await act(async () => void i18n.changeLanguage("en-US"));
    }
  });

  it("opens on General after a launch, and later on the section last open, from the sidebar, the More menu, and ⌘,", async () => {
    await launch();
    await act(async () => navButton("Settings").click());
    expect(open()).toBe("General");
    await act(async () => item("Security").click());

    await act(async () => navButton("History").click());
    await act(async () => navButton("Settings").click());
    expect(open()).toBe("Security");

    await act(async () => navButton("History").click());
    await act(async () => host!.querySelector<HTMLButtonElement>('button[aria-label="More actions"]')!.click());
    await act(async () => [...host!.querySelectorAll<HTMLButtonElement>(".popover button")].find((b) => b.textContent === "Open settings")!.click());
    expect(open()).toBe("Security");

    await act(async () => navButton("History").click());
    await act(async () => actions.navigate({ screen: "settings" }));
    expect(open()).toBe("Security");

    // The choice is not kept between launches.
    quit();
    await launch();
    await act(async () => navButton("Settings").click());
    expect(open()).toBe("General");
  });

  it("opens a section a target names, such as About", async () => {
    await launch();
    await act(async () => actions.navigate({ screen: "settings", section: "about" }));
    expect(title()).toBe("Settings");
    expect(open()).toBe("About");
    await act(async () => actions.navigate({ screen: "settings", section: "nowhere" }));
    expect(open()).toBe("About");
  });
});

// Picking a language in Settings changes the interface already on screen, at once and with no restart
// (harmflow-app#534).
describe("language switch", () => {
  const select = () => host!.querySelector<HTMLSelectElement>("#settings-language")!;
  const label = () => host!.querySelector('label[for="settings-language"]')!.textContent;
  const title = () => host!.querySelector(".topbar__title")!.textContent;
  const open = () => host!.querySelector(".settings__title")!.textContent;
  const openItem = () => host!.querySelector('.settings-nav__item[aria-current="page"]')!.textContent;
  const navLabels = () => [...sidebar().querySelectorAll(".nav__label")].map((l) => l.textContent);
  const saved = () => daemon.sent.filter((r) => r.method === "PATCH" && r.path === "/settings").map((r) => r.body);

  /** Picks a language in the Settings select, as the user does. The daemon saves it and answers it from then on. */
  async function pick(language: Language) {
    daemon.answers.set("/settings", { ...settings, language });
    const setValue = Object.getOwnPropertyDescriptor(HTMLSelectElement.prototype, "value")!.set!;
    await act(async () => {
      setValue.call(select(), language);
      select().dispatchEvent(new Event("change", { bubbles: true }));
    });
  }

  /** The texts on screen read in language, compared with its resource, and Settings is still open on General. */
  function expectShownIn(language: Language) {
    const text = resources[language].translation;
    expect(navLabels()).toEqual((["overview", "executions", "tasks", "history", "systemSchedules", "settings"] as const).map((k) => text.nav[k]));
    expect(title()).toBe(text.screens.settings.title);
    expect(label()).toBe(text.settings.language);
    expect(open()).toBe(text.settings.sections.general);
    expect(openItem()).toBe(text.settings.sections.general);
  }

  it.each(LANGUAGES)("switches the interface on screen from %s to each of the other languages", async (start) => {
    const ready = vi.spyOn(native, "interfaceReady");
    patchStateForTests({ settings: { ...settings, language: start } });
    daemon.answers.set("/settings", { ...settings, language: start });
    try {
      await launch();
      await act(async () => navButton(resources[start].translation.nav.settings).click());
      expectShownIn(start);
      const [shell, control] = [sidebar(), select()];

      for (const language of LANGUAGES.filter((l) => l !== start)) {
        for (const picked of [language, start]) {
          await pick(picked);
          expectShownIn(picked);
          expect(document.documentElement.lang).toBe(picked);
          expect(saved().at(-1)).toEqual({ language: picked });
          // Nothing was mounted again, and the shell was told only once that the interface is ready.
          expect(sidebar()).toBe(shell);
          expect(select()).toBe(control);
          expect(ready).toHaveBeenCalledTimes(1);
        }
      }
      expect(saved()).toHaveLength(4);
    } finally {
      ready.mockRestore();
      // Puts back the language the other tests start in; the switch under test is the select's alone.
      await act(async () => void i18n.changeLanguage("en-US"));
    }
  });
});

// Picking a typeface in Settings switches the fonts of the interface already on screen, at once and with no restart, and
// the choice the daemon saved applies again at the next launch (harmflow-app#486). The choice is the Font of Appearance,
// and General no longer shows it (harmflow-app#825).
describe("typeface switch", () => {
  const select = () => host!.querySelector<HTMLSelectElement>("#settings-typeface")!;
  const section = (name: string) => [...host!.querySelectorAll<HTMLButtonElement>(".settings-nav__item")].find((b) => b.textContent === name)!;
  const chosen = () => document.documentElement.getAttribute("data-typeface");
  const saved = () => daemon.sent.filter((r) => r.method === "PATCH" && r.path === "/settings").map((r) => r.body);

  /** Picks a typeface in the Settings select, as the user does. The daemon saves it and answers it from then on. */
  async function pick(typeface: "harmflow" | "system") {
    daemon.answers.set("/settings", { ...settings, typeface });
    const setValue = Object.getOwnPropertyDescriptor(HTMLSelectElement.prototype, "value")!.set!;
    await act(async () => {
      setValue.call(select(), typeface);
      select().dispatchEvent(new Event("change", { bubbles: true }));
    });
  }

  afterEach(() => document.documentElement.removeAttribute("data-typeface"));

  it("offers HarmFlow and System in Appearance, HarmFlow when the settings name none, and switches the open window", async () => {
    daemon.answers.set("/settings", settings);
    await launch();
    await act(async () => navButton("Settings").click());
    // General, where Settings opens, holds the language and no typeface choice.
    expect(host!.querySelector("#settings-language")).not.toBeNull();
    expect(host!.querySelector("#settings-typeface")).toBeNull();
    await act(async () => section("Appearance").click());
    expect(host!.querySelector('label[for="settings-typeface"]')!.textContent).toBe("Font");
    expect([...select().options].map((o) => [o.value, o.textContent])).toEqual([
      ["harmflow", "HarmFlow"],
      ["system", "System"],
    ]);
    expect(select().value).toBe("harmflow");
    expect(chosen()).toBeNull();
    const [shell, control] = [sidebar(), select()];

    await pick("system");
    expect(chosen()).toBe("system");
    expect(select().value).toBe("system");
    await pick("harmflow");
    expect(chosen()).toBeNull();
    expect(select().value).toBe("harmflow");
    expect(saved()).toEqual([{ typeface: "system" }, { typeface: "harmflow" }]);
    // Nothing was mounted again.
    expect(sidebar()).toBe(shell);
    expect(select()).toBe(control);
  });

  it("applies the saved System typeface at launch, and keeps it for the next launch's first paint", async () => {
    patchStateForTests({ settings: { ...settings, typeface: "system" } });
    await launch();
    expect(chosen()).toBe("system");
    expect(localStorage.getItem("harmflow.typeface")).toBe("system");
  });
});

describe("save", () => {
  it("leaves ⌘S alone outside the task editor, and the editor takes it", async () => {
    await launch();
    for (const screen of ["Overview", "Executions", "Tasks", "History", "System schedules", "Settings"]) {
      await act(async () => navButton(screen).click());
      expect(await press(undefined, { key: "s" })).toBe(false);
    }
    await act(async () => host!.querySelector<HTMLButtonElement>('.topbar__actions button[aria-keyshortcuts="Meta+N"]')!.click());
    await act(async () => [...host!.querySelectorAll<HTMLButtonElement>(".template")].find((b) => b.textContent?.includes("General task"))!.click());
    expect(host!.querySelector(".editor")).not.toBeNull();
    expect(await press(undefined, { key: "s" })).toBe(true);
  });
});

describe("unsaved changes", () => {
  let confirm: MockInstance<typeof native.confirm>;

  beforeEach(() => {
    confirm = vi.spyOn(native, "confirm");
  });

  afterEach(() => {
    confirm.mockRestore();
  });

  const title = () => host!.querySelector(".topbar__title")!.textContent;
  const editor = () => host!.querySelector(".editor");
  const nameField = () => host!.querySelector<HTMLInputElement>(".editor input")!;
  const unsaved = () => host!.querySelector(".editor__dirty")?.textContent ?? null;
  const button = (scope: ParentNode, label: string) => [...scope.querySelectorAll<HTMLButtonElement>("button")].find((b) => b.textContent === label)!;
  const newTaskButton = () => host!.querySelector<HTMLButtonElement>('.topbar__actions button[aria-keyshortcuts="Meta+N"]')!;
  const asked = () => confirm.mock.calls.length;

  /** Lets an answered question reach the screen. */
  const settle = () => act(() => new Promise<void>((resolve) => setImmediate(resolve)));
  const click = async (target: HTMLElement) => {
    await act(async () => target.click());
    await settle();
  };

  /** Picks a template in the topbar's New task picker. */
  async function newTask(template: string) {
    await click(newTaskButton());
    await click([...host!.querySelectorAll<HTMLButtonElement>(".template")].find((b) => b.textContent?.includes(template))!);
  }

  /** Types into a text field as React sees it. */
  async function type(input: HTMLInputElement, value: string) {
    const setValue = Object.getOwnPropertyDescriptor(HTMLInputElement.prototype, "value")!.set!;
    await act(async () => {
      setValue.call(input, value);
      input.dispatchEvent(new Event("input", { bubbles: true }));
    });
  }

  /** A new task's editor with an unsaved name. */
  async function editing() {
    await launch();
    await newTask("General task");
    await type(nameField(), "Release notes");
    expect(unsaved()).toBe("Unsaved changes");
  }

  it("asks before the sidebar leaves, keeps the editor and its tab on Cancel, and leaves on Discard", async () => {
    daemon.answers.set("/tasks/validate", { valid: true, errors: [], warnings: [], yaml: "metadata:\n  name: Release notes\n" });
    await editing();
    await click(button(host!.querySelector(".tabs")!, "YAML"));
    expect(host!.querySelector(".cm-content")).not.toBeNull();

    confirm.mockResolvedValue(false);
    await click(navButton("Executions"));
    expect(confirm).toHaveBeenLastCalledWith("Leaving the editor discards the changes that were not saved.", "Discard unsaved changes?", "Discard", "Cancel");
    // Tasks resets the screen to its list, so it asks too.
    await click(navButton("Tasks"));
    expect(asked()).toBe(2);
    expect(title()).toBe("Tasks");
    expect(unsaved()).toBe("Unsaved changes");
    expect(host!.querySelector('[role="tab"][aria-selected="true"]')!.textContent).toBe("YAML");
    expect(host!.querySelector(".cm-content")!.textContent).toContain("Release notes");

    confirm.mockResolvedValue(true);
    await click(navButton("Executions"));
    expect(asked()).toBe(3);
    expect(title()).toBe("Live executions");
    expect(editor()).toBeNull();

    // The editor is gone, and so is its question.
    await click(navButton("Tasks"));
    await click(navButton("History"));
    expect(asked()).toBe(3);
    expect(title()).toBe("History");
  });

  it("asks before the Help menu's Keyboard Shortcuts leaves, stays on Cancel, and opens Shortcuts on Discard", async () => {
    await editing();
    const fromMenu = () => act(async () => actions.navigate({ screen: "settings", section: "shortcuts" }));

    confirm.mockResolvedValue(false);
    await fromMenu();
    await settle();
    expect(asked()).toBe(1);
    expect(title()).toBe("Tasks");
    expect(unsaved()).toBe("Unsaved changes");

    confirm.mockResolvedValue(true);
    await fromMenu();
    await settle();
    expect(asked()).toBe(2);
    expect(title()).toBe("Settings");
    expect(host!.querySelector(".settings__title")!.textContent).toBe("Shortcuts");
  });

  it("asks before a picked template replaces the editor, with ⌘N too, and Discard opens the picked one", async () => {
    await editing();

    confirm.mockResolvedValue(false);
    await newTask("Script task");
    expect(asked()).toBe(1);
    expect(nameField().value).toBe("Release notes");
    await press(undefined, { key: "n" });
    await click([...host!.querySelectorAll<HTMLButtonElement>(".template")].find((b) => b.textContent?.includes("Script task"))!);
    expect(asked()).toBe(2);
    expect(nameField().value).toBe("Release notes");
    expect(host!.querySelector('[role="dialog"]')).toBeNull();

    confirm.mockResolvedValue(true);
    await newTask("Script task");
    expect(asked()).toBe(3);
    expect(nameField().value).toBe("Script task");
    expect(unsaved()).toBeNull();
  });

  it("starts a GitHub task as the copy of the user's agent a template of theirs selects, with nothing unsaved", async () => {
    const hash = "sha256:" + "c".repeat(64);
    const mine: Template = {
      ...template("triage-issues", "github", { "pt-BR": "Triar issues", "en-US": "Triage issues", "es-ES": "Clasificar issues" }),
      source: "user",
      path: "/t/triage-issues.yaml",
    };
    patchStateForTests({
      templates: [...templates, mine],
      catalog: {
        agents: [
          {
            name: "triager",
            kind: "agent",
            source: "user",
            harnesses: ["claude-code"],
            copy: { prompt: "You triage issues.", description: "Triages issues", modelHarnesses: [], skills: ["labels"], omittedFields: [], hash },
          },
        ],
        skills: [],
        problems: [],
        taskTypes: [{ id: "github", parametersKey: "github" }],
      },
    });
    // The daemon drafts the task as the agent's copy.
    daemon.answers.set(
      "/templates/triage-issues/draft",
      draft("triage-issues", "Triage issues", {
        type: "github",
        prompt: "You triage issues.",
        origin: { agent: "triager", hash },
        skills: ["labels"],
        harness: claudeCode,
        github: { repositories: [{ baseBranch: "main" }] },
      }),
    );
    try {
      await launch();
      await newTask("Triage issues");
      expect(host!.querySelector<HTMLSelectElement>('select[aria-label="Agent"]')!.value).toBe("triager");
      expect(host!.querySelector<HTMLTextAreaElement>(".input--prompt")!.value).toBe("You triage issues.");
      expect(unsaved()).toBeNull();
    } finally {
      patchStateForTests({ catalog: undefined, templates });
    }
  });

  it("asks from the notification bell, the More menu, and a notice or tray target", async () => {
    patchStateForTests({
      unread: [
        {
          id: "n1",
          createdAt: new Date().toISOString(),
          eventType: "execution.failed",
          executionId: "exec-1",
          title: "Nightly failed",
          body: "Exit code 1",
          severity: "error",
          read: false,
        },
      ],
    });
    try {
      await editing();
      confirm.mockResolvedValue(false);

      await click(host!.querySelector<HTMLButtonElement>('button[aria-label="Notifications"]')!);
      await click(host!.querySelector<HTMLButtonElement>(".notice-list button")!);
      expect(asked()).toBe(1);

      await click(host!.querySelector<HTMLButtonElement>('button[aria-label="More actions"]')!);
      await click(button(host!.querySelector(".popover")!, "Open settings"));
      expect(asked()).toBe(2);

      await act(async () => patchStateForTests({ navigation: { executionId: "exec-1", nonce: 1 } }));
      await settle();
      expect(asked()).toBe(3);
      expect(title()).toBe("Tasks");
      expect(nameField().value).toBe("Release notes");

      confirm.mockResolvedValue(true);
      await act(async () => patchStateForTests({ navigation: { executionId: "exec-1", nonce: 2 } }));
      await settle();
      expect(asked()).toBe(4);
      expect(title()).toBe("Live executions");
    } finally {
      patchStateForTests({ unread: [], navigation: undefined });
    }
  });

  it("asks before the app menu's Settings… leaves the editor", async () => {
    await editing();
    confirm.mockResolvedValue(false);
    await act(async () => actions.navigate({ screen: "settings" }));
    await settle();
    expect(asked()).toBe(1);
    expect(title()).toBe("Tasks");
    expect(nameField().value).toBe("Release notes");

    confirm.mockResolvedValue(true);
    await act(async () => actions.navigate({ screen: "settings" }));
    await settle();
    expect(asked()).toBe(2);
    expect(title()).toBe("Settings");
  });

  it("leaves an editor without unsaved changes at once, and a second pick opens the second template", async () => {
    await launch();
    await newTask("General task");
    expect(nameField().value).toBe("General task");
    await newTask("Script task");
    expect(nameField().value).toBe("Script task");
    await newTask("Script task");
    expect(nameField().value).toBe("Script task");

    // The YAML tab's text, put in place by the editor, is no change of the user's.
    daemon.answers.set("/tasks/validate", { valid: true, errors: [], warnings: [], yaml: "metadata:\n  name: Script task\n" });
    await click(button(host!.querySelector(".tabs")!, "YAML"));
    expect(host!.querySelector(".cm-content")).not.toBeNull();
    expect(unsaved()).toBeNull();

    await click(navButton("Executions"));
    expect(title()).toBe("Live executions");
    expect(asked()).toBe(0);
  });

  it("asks before leaving an existing task's editor with an unsaved edit", async () => {
    const summary: TaskSummary = { id: "standup", name: "Standup notes", type: "general", enabled: true, revision: "r1", harness: "claude-code", warnings: [] };
    const document = { apiVersion: "harmflow/v1alpha1", kind: "Task", metadata: { id: "standup", name: "Standup notes" }, spec: { type: "general", prompt: "Write the standup notes." } };
    daemon.answers.set("/tasks/standup", { ...summary, document, effective: document, yaml: "", path: "standup.yaml" } satisfies Task);
    patchStateForTests({ tasks: [summary], tasksLoaded: true });
    try {
      await launch();
      await click(navButton("Tasks"));
      await click(host!.querySelector<HTMLElement>(".task-row__main")!);
      expect(nameField().value).toBe("Standup notes");
      await click(navButton("History"));
      expect(asked()).toBe(0);

      await click(navButton("Tasks"));
      await click(host!.querySelector<HTMLElement>(".task-row__main")!);
      await type(nameField(), "Standup summary");
      confirm.mockResolvedValue(false);
      await click(navButton("History"));
      expect(asked()).toBe(1);
      expect(nameField().value).toBe("Standup summary");

      confirm.mockResolvedValue(true);
      await click(navButton("History"));
      expect(title()).toBe("History");
    } finally {
      patchStateForTests({ tasks: [], tasksLoaded: false });
    }
  });

  // The three settings that keep a draft until confirmed, each made to hold one in its section.
  const drafts: Array<{ draft: string; section: string; hold: () => Promise<void>; held: () => string | null }> = [
    {
      draft: "the log retention period (Apply)",
      section: "Storage",
      hold: () => type(host!.querySelector<HTMLInputElement>("#settings-retention")!, "7"),
      held: () => host!.querySelector<HTMLInputElement>("#settings-retention")!.value,
    },
    {
      draft: "the path variables (Save)",
      section: "Paths",
      hold: async () => {
        await click(button(host!, "Add variable"));
        await type(host!.querySelector<HTMLInputElement>('input[aria-label="Name"]')!, "REPOS");
      },
      held: () => host!.querySelector<HTMLInputElement>('input[aria-label="Name"]')?.value ?? null,
    },
    {
      draft: "the allowed folders (Save)",
      section: "Paths",
      hold: async () => {
        await click(button(host!, "Add folder"));
        await type(host!.querySelector<HTMLInputElement>('input[aria-label="Allowed folder"]')!, "/srv/repos");
      },
      held: () => host!.querySelector<HTMLInputElement>('input[aria-label="Allowed folder"]')?.value ?? null,
    },
    {
      draft: "a harness's path set by hand (its Save)",
      section: "AI tools",
      hold: async () => {
        await click(button(host!, "Set path"));
        await type(host!.querySelector<HTMLInputElement>(".inventory .inline-form input")!, "/opt/claude/bin/claude");
      },
      held: () => host!.querySelector<HTMLInputElement>(".inventory .inline-form input")?.value ?? null,
    },
  ];

  it.each(drafts)("asks before leaving $section with $draft, keeps it on Cancel, and drops it on Discard", async ({ section, hold, held }) => {
    const harness: Harness = {
      id: "claude-code",
      name: "Claude Code",
      detected: true,
      path: "/opt/homebrew/bin/claude",
      pathSource: "path",
      installations: ["/opt/homebrew/bin/claude"],
      authentication: "valid",
      readiness: "ready",
      models: [],
      efforts: [],
      lastCheckedAt: "2026-10-20T19:00:00-03:00",
    };
    patchStateForTests({ harnesses: [harness] });
    const item = (name: string) => [...host!.querySelectorAll<HTMLButtonElement>(".settings-nav__item")].find((b) => b.textContent === name)!;
    const open = () => host!.querySelector(".settings__title")!.textContent;
    try {
      await launch();
      await click(navButton("Settings"));
      await click(item(section));
      const before = held();
      await hold();
      const draft = held();
      expect(draft).not.toBe(before);

      // Declined, from another section and from another screen: the section stays open with the draft as it was.
      confirm.mockResolvedValue(false);
      await click(item("General"));
      expect(confirm).toHaveBeenLastCalledWith(
        "Leaving this section discards the changes that were not saved or applied.",
        "Discard unsaved changes?",
        "Discard",
        "Cancel",
      );
      await click(navButton("History"));
      expect(asked()).toBe(2);
      expect(title()).toBe("Settings");
      expect(open()).toBe(section);
      expect(held()).toBe(draft);

      // Confirmed: the draft is gone, and so is the question.
      confirm.mockResolvedValue(true);
      await click(item("General"));
      expect(asked()).toBe(3);
      expect(open()).toBe("General");
      await click(item(section));
      expect(held()).toBe(before);
      await click(navButton("History"));
      expect(asked()).toBe(3);
      expect(title()).toBe("History");
    } finally {
      patchStateForTests({ harnesses: [] });
    }
  });

  it("asks nothing for a section without a draft, nor for Settings while it is open", async () => {
    await launch();
    await click(navButton("Settings"));
    await click([...host!.querySelectorAll<HTMLButtonElement>(".settings-nav__item")].find((b) => b.textContent === "Storage")!);
    await click(navButton("Settings"));
    await click(navButton("History"));
    expect(asked()).toBe(0);
  });

  it("reports the user's YAML edits alone, not the text its value puts in place", async () => {
    const changes: string[] = [];
    const editorHost = document.body.appendChild(document.createElement("div"));
    const editorRoot = createRoot(editorHost);
    const render = (value: string) => act(async () => editorRoot.render(<YamlEditor value={value} onChange={(v) => changes.push(v)} />));
    try {
      await render("name: Core\n");
      await render("name: Core saved\n");
      expect(editorHost.querySelector(".cm-content")!.textContent).toBe("name: Core saved");
      expect(changes).toEqual([]);

      const view = EditorView.findFromDOM(editorHost.querySelector<HTMLElement>(".cm-editor")!)!;
      await act(async () => view.dispatch({ changes: { from: view.state.doc.length, insert: "id: core\n" } }));
      expect(changes).toEqual(["name: Core saved\nid: core\n"]);
    } finally {
      act(() => editorRoot.unmount());
      editorHost.remove();
    }
  });
});

describe("zoom", () => {
  const zoomIn = { key: "=" };
  const zoomInWithShift = { key: "+", shiftKey: true };
  const zoomOut = { key: "-" };
  const actualSize = { key: "0" };
  let setZoom: MockInstance<typeof native.setZoom>;

  beforeEach(() => {
    setZoom = vi.spyOn(native, "setZoom");
  });

  afterEach(() => {
    setZoom.mockRestore();
  });

  /** The level the web view was last set to, in percent. */
  const level = () => setZoom.mock.lastCall?.[0];

  it("zooms in with ⌘+ and ⌘=, out with ⌘−, and back to 100% with ⌘0, on every screen, from a text field too", async () => {
    await launch();
    expect(level()).toBe(100);
    for (const screen of ["Overview", "Executions", "Tasks", "History", "System schedules", "Settings"]) {
      await act(async () => navButton(screen).click());
      expect(await press(undefined, zoomIn)).toBe(true);
      expect(level()).toBe(110);
      expect(await press(undefined, zoomInWithShift)).toBe(true);
      expect(level()).toBe(125);
      expect(await press(undefined, zoomOut)).toBe(true);
      expect(level()).toBe(110);
      expect(await press(undefined, actualSize)).toBe(true);
      expect(level()).toBe(100);
    }

    await act(async () => navButton("History").click());
    const search = host!.querySelector<HTMLInputElement>(".app__content input")!;
    search.focus();
    expect(await press(search, zoomOut)).toBe(true);
    expect(level()).toBe(90);
  });

  it("takes the keys from the YAML editor, whose keymap lets them through", async () => {
    await launch();
    const editorHost = host!.querySelector(".app__content")!.appendChild(document.createElement("div"));
    const editorRoot = createRoot(editorHost);
    await act(async () => editorRoot.render(<YamlEditor value={"name: Core\n"} onChange={() => {}} />));
    try {
      const content = editorHost.querySelector<HTMLElement>(".cm-content")!;
      content.focus();
      expect(await press(content, zoomInWithShift)).toBe(true);
      expect(level()).toBe(110);
      expect(await press(content, actualSize)).toBe(true);
      expect(level()).toBe(100);
    } finally {
      act(() => editorRoot.unmount());
    }
  });

  it("takes the keys while a dialog is open, and from a control in it", async () => {
    await launch();
    await act(async () => [...host!.querySelectorAll<HTMLButtonElement>("button")].find((b) => b.textContent === "New task")!.click());
    expect(host!.querySelector('[aria-modal="true"]')).not.toBeNull();
    expect(await press(undefined, zoomIn)).toBe(true);
    expect(level()).toBe(110);
    const template = host!.querySelector<HTMLElement>('[aria-modal="true"] .template')!;
    template.focus();
    expect(await press(template, zoomOut)).toBe(true);
    expect(level()).toBe(100);
    expect(host!.querySelector('[aria-modal="true"]')).not.toBeNull(); // the dialog stays open
  });

  it("takes the keys on the onboarding screen", async () => {
    patchStateForTests({ settings: { ...settings, onboardingCompleted: false } });
    await launch();
    expect(host!.querySelector(".onboarding")).not.toBeNull();
    expect(await press(undefined, zoomIn)).toBe(true);
    expect(level()).toBe(110);
    expect(await press(undefined, actualSize)).toBe(true);
    expect(level()).toBe(100);
  });

  it("takes the keys on the daemon-down screen", async () => {
    // The screen shows inside the desktop shell alone; everything else here stays a plain browser's.
    native.available = true;
    localStorage.setItem("harmflow.onboarded", "1");
    patchStateForTests({ daemonRunning: false });
    try {
      await launch();
      expect(host!.querySelector(".daemon-down")).not.toBeNull();
      expect(await press(undefined, zoomOut)).toBe(true);
      expect(level()).toBe(90);
      expect(await press(undefined, actualSize)).toBe(true);
      expect(level()).toBe(100);
    } finally {
      native.available = false;
    }
  });

  it("stops at 150% and at 80% without wrapping, and the keypad's + and − work too", async () => {
    await launch();
    for (let i = 0; i < 6; i++) await press(undefined, { key: "+", code: "NumpadAdd" });
    expect(level()).toBe(150);
    expect(setZoom.mock.calls.map(([percent]) => percent)).toEqual([100, 110, 125, 150]);
    for (let i = 0; i < 8; i++) await press(undefined, { key: "-", code: "NumpadSubtract" });
    expect(level()).toBe(80);
    expect(await press(undefined, { key: "-", code: "NumpadSubtract" })).toBe(true); // taken, though it moves nothing
    expect(level()).toBe(80);
  });

  it("keeps a held key zooming, up to the end of the range", async () => {
    await launch();
    await press(undefined, zoomIn);
    expect(await press(undefined, { ...zoomIn, repeat: true })).toBe(true);
    expect(await press(undefined, { ...zoomIn, repeat: true })).toBe(true);
    expect(await press(undefined, { ...zoomIn, repeat: true })).toBe(true);
    expect(level()).toBe(150);
  });

  it("leaves the keys alone with Control or Option, and − and 0 with Shift", async () => {
    await launch();
    expect(await press(undefined, { ...zoomIn, ctrlKey: true })).toBe(false);
    expect(await press(undefined, { ...zoomIn, altKey: true })).toBe(false);
    expect(await press(undefined, { ...zoomOut, shiftKey: true })).toBe(false);
    expect(await press(undefined, { ...actualSize, shiftKey: true })).toBe(false);
    expect(await press(undefined, { ...zoomIn, metaKey: false })).toBe(false);
    expect(setZoom.mock.calls.map(([percent]) => percent)).toEqual([100]);
  });

  it("keeps the level across a restart of the app", async () => {
    await launch();
    await press(undefined, zoomIn);
    await press(undefined, zoomIn);
    expect(level()).toBe(125);
    quit();

    setZoom.mockClear();
    await launch();
    expect(setZoom.mock.calls.map(([percent]) => percent)).toEqual([125]);
    await press(undefined, actualSize);
    quit();

    setZoom.mockClear();
    await launch();
    expect(setZoom.mock.calls.map(([percent]) => percent)).toEqual([100]);
  });

  it("opens at 100% when the kept level is not one of the steps", async () => {
    localStorage.setItem("harmflow.zoom", "175");
    await launch();
    expect(level()).toBe(100);
  });

  it("applies the kept level before it tells the shell the interface is ready, even when the zoom fails", async () => {
    const ready = vi.spyOn(native, "interfaceReady");
    const logged = vi.spyOn(console, "error").mockImplementation(() => {});
    try {
      let applied!: () => void;
      setZoom.mockImplementationOnce(() => new Promise<void>((resolve) => (applied = resolve)));
      localStorage.setItem("harmflow.zoom", "125");
      await launch();
      expect(setZoom).toHaveBeenCalledWith(125);
      expect(ready).not.toHaveBeenCalled();
      await act(async () => applied());
      expect(ready).toHaveBeenCalledTimes(1);
      quit();

      ready.mockClear();
      setZoom.mockRejectedValueOnce(new Error("not allowed"));
      await launch();
      expect(ready).toHaveBeenCalledTimes(1);
      expect(logged).toHaveBeenCalledWith("HarmFlow: zoom not applied", expect.objectContaining({ message: "not allowed" }));
    } finally {
      ready.mockRestore();
      logged.mockRestore();
    }
  });

  // Settings → Appearance shows the level the keys set and sets the same one, at its fixed steps (harmflow-app#825).
  describe("in Settings → Appearance", () => {
    const control = () => host!.querySelector<HTMLSelectElement>("#settings-zoom")!;
    const typeface = () => host!.querySelector<HTMLSelectElement>("#settings-typeface")!;
    const appearance = () => host!.querySelector(".settings__section")!;

    async function openAppearance() {
      await act(async () => navButton("Settings").click());
      await act(async () => [...host!.querySelectorAll<HTMLButtonElement>(".settings-nav__item")].find((b) => b.textContent === "Appearance")!.click());
    }

    /** Picks a value in a select, as the user does. */
    async function pick(select: HTMLSelectElement, value: string) {
      const setValue = Object.getOwnPropertyDescriptor(HTMLSelectElement.prototype, "value")!.set!;
      await act(async () => {
        setValue.call(select, value);
        select.dispatchEvent(new Event("change", { bubbles: true }));
      });
    }

    afterEach(() => document.documentElement.removeAttribute("data-typeface"));

    it("holds Zoom, Font, and the metric cards, and no Font size control", async () => {
      await launch();
      await openAppearance();
      expect([...appearance().querySelectorAll(".panel__title")].map((h) => h.textContent)).toEqual(["Zoom", "Font", "Metric cards"]);
      expect([...appearance().querySelectorAll("select")].map((s) => s.id)).toEqual(["settings-zoom", "settings-typeface"]);
      expect([...appearance().querySelectorAll(".setting-row__label")].map((l) => l.textContent)).toEqual(["Zoom", "Font"]);
      expect(appearance().textContent).not.toMatch(/font size/i);
    });

    it("shows the level the keys set, sets it at the fixed steps alone, and the keys move on from the pick", async () => {
      await launch();
      expect(await press(undefined, zoomIn)).toBe(true);
      await openAppearance();
      expect([...control().options].map((o) => [o.value, o.textContent])).toEqual([
        ["80", "80%"],
        ["90", "90%"],
        ["100", "100%"],
        ["110", "110%"],
        ["125", "125%"],
        ["150", "150%"],
      ]);
      expect(control().value).toBe("110");

      await pick(control(), "125");
      expect(level()).toBe(125);
      expect(control().value).toBe("125");
      expect(await press(undefined, zoomOut)).toBe(true);
      expect(level()).toBe(110);
      expect(control().value).toBe("110");
      expect(await press(undefined, actualSize)).toBe(true);
      expect(level()).toBe(100);
      expect(control().value).toBe("100");
    });

    it("keeps the picked level across a restart of the app", async () => {
      await launch();
      await openAppearance();
      await pick(control(), "90");
      expect(level()).toBe(90);
      quit();

      setZoom.mockClear();
      await launch();
      expect(setZoom.mock.calls.map(([percent]) => percent)).toEqual([90]);
      await openAppearance();
      expect(control().value).toBe("90");
    });

    it("has no reset action: picking 100% and HarmFlow is the reset, and ⌘0 leaves the typeface alone", async () => {
      localStorage.setItem("harmflow.zoom", "125");
      patchStateForTests({ settings: { ...settings, typeface: "system" } });
      daemon.answers.set("/settings", { ...settings, typeface: "system" });
      await launch();
      await openAppearance();
      expect(control().value).toBe("125");
      expect(typeface().value).toBe("system");
      expect(document.documentElement.getAttribute("data-typeface")).toBe("system");
      // Nothing to press for Zoom and Font: their two selects are all they hold. The metric cards' list is apart.
      expect([...appearance().querySelectorAll("button, input, textarea")].filter((el) => !el.closest(".metric-cards"))).toEqual([]);

      // ⌘0 is the zoom's Actual Size, never the font's.
      expect(await press(undefined, actualSize)).toBe(true);
      expect(level()).toBe(100);
      expect(typeface().value).toBe("system");
      expect(document.documentElement.getAttribute("data-typeface")).toBe("system");

      await pick(control(), "150");
      await pick(control(), "100");
      expect(level()).toBe(100);
      daemon.answers.set("/settings", { ...settings, typeface: "harmflow" });
      await pick(typeface(), "harmflow");
      expect(typeface().value).toBe("harmflow");
      expect(document.documentElement.getAttribute("data-typeface")).toBeNull();
      expect(daemon.sent.filter((r) => r.method === "PATCH" && r.path === "/settings").map((r) => r.body)).toEqual([{ typeface: "harmflow" }]);
      expect([...appearance().querySelectorAll("button, input, textarea")].filter((el) => !el.closest(".metric-cards"))).toEqual([]);
    });
  });
});

describe("daemon restart", () => {
  it("keeps the shell while the daemon restarts, and shows the daemon-down screen once it is down for good", async () => {
    // The daemon-down screen shows inside the desktop shell alone.
    native.available = true;
    localStorage.setItem("harmflow.onboarded", "1");
    patchStateForTests({ daemonRunning: false, daemonRestart: "restarting" });
    try {
      await launch();
      expect(host!.querySelector(".app")).not.toBeNull();
      expect(host!.querySelector(".daemon-down")).toBeNull();
      await act(async () => patchStateForTests({ daemonRestart: "idle" }));
      expect(host!.querySelector(".daemon-down")).not.toBeNull();
    } finally {
      native.available = false;
      patchStateForTests({ daemonRestart: "idle" });
    }
  });
});

describe("render errors", () => {
  let logged: MockInstance<typeof console.error>;

  beforeEach(() => {
    logged = vi.spyOn(console, "error").mockImplementation(() => {});
  });

  afterEach(() => {
    boom.screen = boom.sidebar = false;
    logged.mockRestore();
  });

  const alert = () => host!.querySelector<HTMLElement>('[role="alert"]');
  const button = (label: string) => [...alert()!.querySelectorAll("button")].find((b) => b.textContent === label);

  it("replaces only the screen that throws, below the sidebar and the header", async () => {
    boom.screen = true;
    await launch();
    expect(alert()!.closest(".app__content")).not.toBeNull();
    expect(alert()!.textContent).toContain("This screen could not be shown");
    expect(alert()!.textContent).toContain("Boom in a screen");
    expect(button("Reload")).toBeDefined();
    expect(alert()!.querySelector('button[aria-label="Copy"]')).not.toBeNull();
    // The copied details hold the stack and React's component stack too.
    expect(alert()!.querySelector("pre")!.textContent).toMatch(/Boom in a screen[\s\S]+ExecutionsScreen/);

    expect(sidebar().querySelectorAll(".nav__item")).toHaveLength(6);
    expect(host!.querySelector(".topbar")!.textContent).toContain("Daemon connected");
  });

  it("leaves the error behind when the sidebar opens another screen", async () => {
    boom.screen = true;
    await launch();
    await act(async () => navButton("Settings").click());
    expect(alert()).toBeNull();
    expect(host!.querySelector(".screen.settings")).not.toBeNull();
  });

  it("shows the message and a reload over the whole window when the sidebar throws", async () => {
    boom.sidebar = true;
    await launch();
    expect(host!.querySelector(".sidebar")).toBeNull();
    expect(alert()!.closest(".crash-root")).not.toBeNull();
    expect(alert()!.textContent).toContain("The interface could not be shown");
    expect(alert()!.textContent).toContain("Boom in the sidebar");
    expect(button("Reload")).toBeDefined();
    expect(host!.textContent).not.toBe("");
  });

  it("logs a caught error with its component stack", async () => {
    boom.screen = true;
    await launch();
    expect(logged).toHaveBeenCalledWith(
      "HarmFlow: render error",
      expect.objectContaining({ message: "Boom in a screen" }),
      expect.stringContaining("ExecutionsScreen"),
    );
  });

  it("logs an error that no boundary catches", async () => {
    function Thrower(): never {
      throw new Error("Boom outside every boundary");
    }
    // Inside act(), React rethrows an uncaught error instead of passing it to the root's handler.
    const scope = globalThis as { IS_REACT_ACT_ENVIRONMENT?: boolean };
    scope.IS_REACT_ACT_ENVIRONMENT = false;
    try {
      host = document.body.appendChild(document.createElement("div"));
      root = createRoot(host, rootOptions);
      flushSync(() => root!.render(createElement(Thrower)));
    } finally {
      scope.IS_REACT_ACT_ENVIRONMENT = true;
    }
    expect(host.textContent).toBe("");
    expect(logged).toHaveBeenCalledWith(
      "HarmFlow: uncaught render error",
      expect.objectContaining({ message: "Boom outside every boundary" }),
      expect.stringContaining("Thrower"),
    );
  });
});

describe("startup", () => {
  it("tells the shell once, after the first commit, that the interface is ready", async () => {
    const ready = vi.spyOn(native, "interfaceReady");
    try {
      await launch();
      expect(ready).toHaveBeenCalledTimes(1);
      await press(); // a render after the first one
      expect(ready).toHaveBeenCalledTimes(1);
    } finally {
      ready.mockRestore();
    }
  });

  it("paints a text-free placeholder with no inline style, which the first render replaces", async () => {
    const html = readFileSync(join(__dirname, "..", "index.html"), "utf8");
    expect(html).not.toMatch(/<style|\sstyle=/i);
    const placeholder = new DOMParser().parseFromString(html, "text/html").getElementById("root")!;
    expect(placeholder.querySelector(".boot svg")).not.toBeNull();
    expect(placeholder.textContent!.trim()).toBe("");

    host = document.body.appendChild(document.createElement("div"));
    host.innerHTML = placeholder.innerHTML;
    await launch();
    expect(host.querySelector(".boot")).toBeNull();
    expect(host.querySelector(".app")).not.toBeNull();
  });
});

// A fresh installation: settings as a fresh data folder answers them, the daemon stopped, and the desktop's bridge
// there to start it. Once started, the stand-in daemon has Claude Code detected and ready, Codex absent, and Git and
// gh detected, gh signed in. Each case walks first use from its first step, by one route to a first task.
describe("first use", () => {
  const fresh: Settings = { ...settings, autostart: { enabled: false, mechanism: "launchd" }, onboardingCompleted: false };
  const checkedAt = "2026-10-20T19:00:00-03:00";
  const detected: Harness[] = [
    {
      id: "claude-code",
      name: "Claude Code",
      detected: true,
      version: "2.1.3",
      path: "/opt/homebrew/bin/claude",
      pathSource: "path",
      installations: ["/opt/homebrew/bin/claude"],
      authentication: "valid",
      readiness: "ready",
      models: [],
      efforts: [],
      lastCheckedAt: checkedAt,
    },
    { id: "codex", name: "Codex", detected: false, installations: [], authentication: "unknown", readiness: "not_installed", models: [], efforts: [], lastCheckedAt: checkedAt },
  ];
  const tools: Tool[] = [
    { id: "git", detected: true, version: "2.50.1", path: "/usr/bin/git" },
    { id: "gh", detected: true, version: "2.83.0", path: "/opt/homebrew/bin/gh", authentication: "valid" },
  ];

  const summary: TaskSummary = {
    id: "implement-github-issues",
    name: "Implement GitHub issues",
    type: "github",
    enabled: true,
    revision: "r1",
    harness: "claude-code",
    warnings: [],
  };
  const document = { apiVersion: "harmflow/v1alpha1", kind: "Task", metadata: { id: summary.id, name: summary.name }, spec: { type: "github" } };
  const saved = { ...summary, document, effective: document, yaml: "", path: `${summary.id}.yaml` } satisfies Task;
  const upcoming = { waiting: [], upcoming: [{ taskId: summary.id, taskName: summary.name, nextFireAt: "2099-01-01T10:00:00Z" }], workItems: [] };

  let start: MockInstance<typeof native.startDaemon>;

  beforeEach(() => {
    // The settings the daemon serves change only with a PATCH, which finishing first use sends.
    let served = fresh;
    daemon.answers.set("/settings", (method: string) => (method === "PATCH" ? (served = { ...served, onboardingCompleted: true }) : served));
    patchStateForTests({ settings: fresh, daemonRunning: false, connection: "daemon_stopped", harnesses: [], tools: [] });
    native.available = true;
    // The daemon answers its health, harnesses, and tools only once the bridge started it.
    start = vi.spyOn(native, "startDaemon").mockImplementation(async () => {
      daemon.answers.set("/health", { status: "ok", version: "0.1.0", apiVersion: "v1", pid: 4242, startedAt: checkedAt });
      daemon.answers.set("/harnesses", detected);
      daemon.answers.set("/tools", tools);
      return { running: true, pid: 4242 };
    });
  });

  afterEach(() => {
    start.mockRestore();
    native.available = false;
    patchStateForTests({ connection: "connected", daemonRunning: true, harnesses: [], tools: [], tasks: [], tasksLoaded: false, health: undefined });
  });

  const title = () => host!.querySelector(".topbar__title")?.textContent ?? null;
  const step = () => host!.querySelector(".onboarding__header .mono")?.textContent ?? null;
  const heading = () => host!.querySelector(".onboarding__step h2")?.textContent ?? null;
  const templateButtons = () => [...host!.querySelectorAll<HTMLButtonElement>(".onboarding .template")];
  const rows = () =>
    [...host!.querySelectorAll(".onboarding .harness-row")].map((row) => [
      row.querySelector("strong")!.textContent,
      row.querySelector(".mono")!.textContent,
      row.querySelector(".chip")!.textContent,
    ]);
  const dialogButton = (label: string) => [...host!.querySelectorAll<HTMLButtonElement>('[role="dialog"] button')].find((b) => b.textContent === label)!;
  const posts = (path: string) => daemon.sent.filter((r) => r.method === "POST" && r.path === path);
  const reads = (from: number) => daemon.sent.slice(from).filter((r) => r.method === "GET").map((r) => r.path);

  /** Lets the stand-in daemon's answers reach the screen. */
  const settle = () => act(() => new Promise<void>((resolve) => setImmediate(resolve)));
  const click = async (target: HTMLElement) => {
    await act(async () => target.click());
    await settle();
  };

  /** Types into a text field as React sees it. */
  async function type(input: HTMLInputElement, value: string) {
    const setValue = Object.getOwnPropertyDescriptor(HTMLInputElement.prototype, "value")!.set!;
    await act(async () => {
      setValue.call(input, value);
      input.dispatchEvent(new Event("input", { bubbles: true }));
    });
  }

  /** Walks first use from its first step to the first-task step, starting the daemon by hand on the way. */
  async function toFirstTask() {
    await launch();
    expect(step()).toBe("Step 1 of 5");
    expect(heading()).toBe("Everything runs on this computer");
    expect([...host!.querySelectorAll(".onboarding__points li")].map((li) => li.textContent)).toEqual([
      "Tasks, state, and logs stay on this machine.",
      "Each task declares what its session may touch; HarmFlow applies it through the AI tool's own controls and warns when a restriction can't be enforced.",
      "GitHub work uses your own gh and Git sign-in. What a GitHub task does there is what its prompt, agents, and skills say.",
      "The dashboard talks to the daemon over an authenticated local API.",
    ]);

    await click(contentOrCard("Next"));
    expect(heading()).toBe("AI tools and command-line tools found");
    expect(host!.querySelector(".onboarding__step .muted")!.textContent).toBe("The daemon is not running yet.");
    expect(rows()).toEqual([]);
    const before = daemon.sent.length;
    await click(contentOrCard("Start the daemon now"));
    expect(start).toHaveBeenCalledTimes(1);
    expect(reads(before)).toEqual(expect.arrayContaining(["/health", "/harnesses", "/tools"]));
    // The event stream connects to the started daemon, as startSync reports it.
    await act(async () => patchStateForTests({ connection: "connected", daemonRunning: true }));
    expect(rows()).toEqual([
      ["Claude Code", "2.1.3 · /opt/homebrew/bin/claude", "Ready"],
      ["Codex", "Not detected", "Not installed"],
      ["Git", "2.50.1 · /usr/bin/git", "Detected"],
      ["GitHub CLI (gh)", "2.83.0 · /opt/homebrew/bin/gh", "Authenticated"],
    ]);
    expect(contentOrCard("Start the daemon now")).toBeUndefined();

    await click(contentOrCard("Next"));
    expect(heading()).toBe("The daemon");
    expect(host!.querySelector(".onboarding__step .chip")!.textContent).toBe("The daemon is running.");
    expect(contentOrCard("Start the daemon now")).toBeUndefined();
    const autostart = host!.querySelector<HTMLInputElement>('.onboarding input[type="checkbox"]')!;
    expect(autostart.checked).toBe(false);
    expect(autostart.closest("label")!.textContent).toBe("Start the daemon automatically with the system");

    await click(contentOrCard("Next"));
    expect(step()).toBe("Step 4 of 5");
    expect(heading()).toBe("Your first task");
    expect(templateButtons().map((b) => b.querySelector("strong")!.textContent)).toEqual(["General task", "Implement GitHub issues", "Script task"]);
    expect(templateButtons().every((b) => !b.disabled)).toBe(true);
    expect(contentOrCard("Import").disabled).toBe(false);
  }

  /** Finishes first use from its last step, which a saved first task brings it back to (harmflow-app#809). */
  async function toExecutions() {
    expect(step()).toBe("Step 5 of 5");
    daemon.answers.set("/queue", upcoming);
    await click(contentOrCard("Go to live executions"));
    expect(host!.querySelector(".onboarding")).toBeNull();
    expect(title()).toBe("Live executions");
    expect(getState().tasks).toEqual([summary]);
    expect(firstQueued()).toBe(summary.name);
    expect(start).toHaveBeenCalledTimes(1);
  }

  it("offers every step, and a task drafted from the GitHub issues template, once saved, leads to the Executions screen", async () => {
    await toFirstTask();
    daemon.answers.set("/tasks", (method: string) => (method === "POST" ? saved : [summary]));
    await click(templateButtons().find((b) => b.textContent?.includes("Implement GitHub issues"))!);
    expect(title()).toBe("Tasks");
    expect(daemon.sent.filter((r) => r.path.endsWith("/draft"))).toEqual([
      { method: "POST", path: "/templates/hf-github-issues/draft", body: { language: "en-US" } },
    ]);

    // The drafted task's editor asks for its repository, its AI tool, and its schedule.
    const section = (id: string) => host!.querySelector(`.editor #section-${id}`)!;
    expect(section("type").querySelector("h3")!.textContent).toBe("Type parameters — GitHub");
    const repository = section("type").querySelector<HTMLInputElement>('input[placeholder="owner/repo"]')!;
    expect(repository.value).toBe("");
    expect(section("harness").querySelector("h3")!.textContent).toBe("AI tool");
    expect(section("harness").querySelector<HTMLSelectElement>("select")!.value).toBe("claude-code");
    expect(section("schedule").querySelector("h3")!.textContent).toBe("Schedule");
    const interval = [...section("schedule").querySelectorAll<HTMLButtonElement>('[role="radio"]')].find((b) => b.textContent === "Interval")!;

    await type(repository, "octo/app");
    await type(section("type").querySelector<HTMLInputElement>('input[placeholder="${PROJECTS_ROOT}/repo"]')!, "/srv/repos/app");
    await click(interval);
    await click(host!.querySelector<HTMLButtonElement>('.editor button[aria-keyshortcuts="Meta+S"]')!);
    expect(posts("/tasks")).toHaveLength(1);
    const { spec } = (posts("/tasks")[0].body as { document: { spec: Record<string, unknown> } }).document;
    expect(spec).toMatchObject({
      type: "github",
      github: { repositories: [{ name: "octo/app", localPath: "/srv/repos/app", baseBranch: "main" }] },
      harness: { preferred: { provider: "claude-code" } },
      schedule: { interval: "1h" },
    });
    expect(host!.querySelector(".editor")).toBeNull();

    await toExecutions();
  });

  it("offers every step, and Import opens the import dialog, whose task, once imported, leads to the Executions screen", async () => {
    await toFirstTask();
    daemon.answers.set("/tasks/validate", { valid: true, errors: [], warnings: [], document });
    daemon.answers.set("/tasks/import", saved);
    daemon.answers.set("/tasks", [summary]);
    await click(contentOrCard("Import"));
    expect(title()).toBe("Tasks");
    expect(host!.querySelector('[role="dialog"] h2')!.textContent).toBe("Import a task");
    const yaml = host!.querySelector<HTMLTextAreaElement>('[role="dialog"] textarea')!;
    const setValue = Object.getOwnPropertyDescriptor(HTMLTextAreaElement.prototype, "value")!.set!;
    await act(async () => {
      setValue.call(yaml, "metadata:\n  name: Implement GitHub issues\n");
      yaml.dispatchEvent(new Event("input", { bubbles: true }));
    });
    await click(dialogButton("Import"));
    expect(posts("/tasks/import")).toHaveLength(1);
    expect(host!.querySelector('[role="dialog"]')).toBeNull();

    await toExecutions();
  });
});

// A first launch: nothing stored, and a daemon with nothing saved, whose settings are its defaults.
describe("first launch", () => {
  // What GET /settings answers before anything is saved: the language follows the system's, onboarding is not done.
  const defaults: Settings = { ...settings, language: "system", onboardingCompleted: false };
  const stubs: MockInstance[] = [];
  let lang: string;

  beforeEach(async () => {
    lang = document.documentElement.lang;
    patchStateForTests({ settings: undefined });
    daemon.answers.set("/settings", defaults);
    // An official language neither case expects, so each reads the language its startup applied, not one left before.
    await i18n.changeLanguage("pt-BR");
    document.documentElement.lang = "pt-BR";
  });

  afterEach(async () => {
    for (const stub of stubs.splice(0)) stub.mockRestore();
    await act(async () => void i18n.changeLanguage("en-US"));
    document.documentElement.lang = lang;
  });

  /** Has the system report its languages as tags alone. */
  function systemLanguages(...tags: string[]) {
    stubs.push(vi.spyOn(navigator, "languages", "get").mockReturnValue(tags), vi.spyOn(navigator, "language", "get").mockReturnValue(tags[0]));
  }

  /** Mounts the interface, then answers its first read of the settings, which startSync makes at startup. */
  async function firstLaunch() {
    await launch();
    await act(async () => void (await actions.refreshSettings()));
  }

  const welcome = () => host!.querySelector(".onboarding h1")?.textContent;

  it("opens in the system's language when it is official", async () => {
    systemLanguages("es-ES");
    expect(localStorage.getItem("harmflow.language")).toBeNull();
    await firstLaunch();
    expect(getState().settings?.language).toBe("system");
    expect(welcome()).toBe("Te damos la bienvenida a HarmFlow");
    expect(i18n.language).toBe("es-ES");
    expect(document.documentElement.lang).toBe("es-ES");
  });

  it("opens in en-US when the system's language is not official", async () => {
    systemLanguages("fr-FR");
    expect(localStorage.getItem("harmflow.language")).toBeNull();
    await firstLaunch();
    expect(getState().settings?.language).toBe("system");
    expect(welcome()).toBe("Welcome to HarmFlow");
    expect(i18n.language).toBe("en-US");
    expect(document.documentElement.lang).toBe("en-US");
  });
});

// harmflow-app#1134: the user turned one sidebar widget off, the daemon kept it, and both restarted. The app opened
// again holds no settings until the daemon answers them, takes the widget's setting from that answer, and never shows
// or reads that widget; the other is shown and read, and Settings → General shows both as the daemon answered them.
describe("sidebar widgets after a restart", () => {
  const gauges: SystemGauges = { cpuPercent: 12, memoryUsedBytes: 2.1e9, memoryTotalBytes: 16e9, diskUsedBytes: 48e9, diskTotalBytes: 500e9 };
  const limits: GitHubRateLimit = { rest: { limit: 2000, used: 500, resetAt: "2026-11-14T10:00:00Z" } };
  // Each widget: its panel's title, the path it reads, its setting, its switch in General, and what its panel shows
  // once read.
  const widgets = {
    System: {
      title: "gauges-title",
      path: "/system",
      setting: "showSystemWidget",
      toggle: "settings-system-widget",
      label: "Show System widget",
      shown: (panel: Element) => panel.querySelector(".gauge__text")?.textContent,
      reading: "12%",
    },
    GitHub: {
      title: "github-gauges-title",
      path: "/github/rate-limit",
      setting: "showGitHubWidget",
      toggle: "settings-github-widget",
      label: "Show GitHub widget",
      shown: (panel: Element) => panel.querySelector(".gauge__label")?.textContent,
      reading: "REST",
    },
  } as const;
  const panel = (title: string) => host!.querySelector(`#${title}`)?.closest("section.gauges-panel") ?? null;
  const reads = (path: string) => daemon.sent.filter((r) => r.method === "GET" && r.path === path).length;
  const toggle = (id: string) => host!.querySelector<HTMLInputElement>(`input#${id}`)!;
  /** Moves the gauges' clock by ms, letting each read it starts answer. */
  const elapse = (ms: number) => act(async () => void (await vi.advanceTimersByTimeAsync(ms)));

  beforeEach(() => {
    // A restarted app holds nothing the daemon has not answered yet: no settings and no gauges.
    patchStateForTests({ settings: undefined, system: undefined, github: undefined });
    daemon.answers.set("/system", gauges);
    daemon.answers.set("/github/rate-limit", limits);
    // The gauges' clock is the sidebar's intervals; nothing else is faked.
    vi.useFakeTimers({ toFake: ["setInterval"] });
  });

  afterEach(() => {
    vi.useRealTimers();
    patchStateForTests({ github: undefined });
  });

  it.each([
    ["System", "GitHub"],
    ["GitHub", "System"],
  ] as const)("keeps the %s widget hidden and unread when the daemon answers its setting off, the %s widget shown and read", async (off, on) => {
    const [hidden, other] = [widgets[off], widgets[on]];
    daemon.answers.set("/settings", { ...settings, [hidden.setting]: false, [other.setting]: true });

    await launch();
    expect(layout()).toBe("expanded");
    // Until the daemon answers the settings, neither widget is read.
    expect([reads(hidden.path), reads(other.path)]).toEqual([0, 0]);
    // The start's first read of the settings, as startSync makes it.
    await act(async () => void (await actions.refreshSettings()));
    expect(getState().settings).toMatchObject({ [hidden.setting]: false, [other.setting]: true });

    // Two ticks of the gauges' clock, which reads every 5 seconds.
    await elapse(11000);
    expect(panel(hidden.title)).toBeNull();
    expect(reads(hidden.path)).toBe(0);
    expect(other.shown(panel(other.title)!)).toBe(other.reading);
    expect(reads(other.path)).toBe(3);

    // Settings opens on General, through the sidebar, with both switches as the daemon answered them.
    await act(async () => navButton("Settings").click());
    expect(host!.querySelector(".settings__title")?.textContent).toBe("General");
    expect(host!.querySelector(`label[for="${hidden.toggle}"]`)?.textContent).toBe(hidden.label);
    expect(toggle(hidden.toggle).checked).toBe(false);
    expect(host!.querySelector(`label[for="${other.toggle}"]`)?.textContent).toBe(other.label);
    expect(toggle(other.toggle).checked).toBe(true);
    // Nothing was saved: both settings are the daemon's own.
    expect(daemon.sent.filter((r) => r.method === "PATCH")).toEqual([]);
    expect(reads(hidden.path)).toBe(0);
  });
});

// harmflow-app#522: two tasks failed while no desktop app ran, and the daemon holds both notices as unread. The
// dashboard started afterwards fetches them as it starts, with no live event, and shows both in the header's bell,
// unread, without marking either read. It runs the real start, so it comes last: the start opens once per module.
describe("notices held while no dashboard ran", () => {
  const settle = () => act(() => new Promise<void>((resolve) => setImmediate(resolve)));
  const held = (id: string, task: string, executionId: string) => ({
    id,
    createdAt: new Date().toISOString(),
    eventType: "execution.failed",
    taskId: task,
    executionId,
    title: "Execution failed",
    body: `Task ${task} failed: boom`,
    severity: "error",
    read: false,
    params: { taskName: `Task ${task}`, executionId, error: "boom" },
  });

  it("shows both unread with their translated titles once it starts, and marks neither read", async () => {
    daemon.answers.set("/notifications?unread=true", [held("ntf-2", "second", "exec-2"), held("ntf-1", "first", "exec-1")]);
    const notify = vi.spyOn(native, "notify");
    // The real start also sets the periodic refreshes: under fake intervals, none of them ever fires.
    vi.useFakeTimers({ toFake: ["setInterval"] });
    sync.real = true;
    try {
      await launch();
      await settle(); // the start's fetches answer

      expect(daemon.sent.filter((r) => r.path === "/notifications?unread=true")).toHaveLength(1);
      const bell = host!.querySelector<HTMLButtonElement>('button[aria-label="Notifications"]')!;
      expect(bell.querySelector(".badge")?.textContent).toBe("2");
      await act(async () => bell.click());
      await settle();
      const titles = [...host!.querySelectorAll(".popover button .list-row__title")].map((t) => t.textContent);
      expect(titles).toEqual(["Task second failed", "Task first failed"]);

      expect(daemon.sent.filter((r) => r.path.startsWith("/notifications/read"))).toEqual([]);
      expect(getState().unread.map((n) => n.id)).toEqual(["ntf-2", "ntf-1"]);
      // Fetched, not received live: the shell is asked for no native notice.
      expect(notify).not.toHaveBeenCalled();
    } finally {
      sync.real = false;
      vi.useRealTimers();
      notify.mockRestore();
      patchStateForTests({ unread: [] });
    }
  });
});
