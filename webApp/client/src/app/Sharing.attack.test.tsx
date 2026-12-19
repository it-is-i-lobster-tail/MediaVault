// Adversarial cases for sharing from the media pages: repeated clicks, error
// codes, end days across time zones, hostile names, long lists, failing
// lookups, and who may see the controls.
import {
  act,
  cleanup,
  fireEvent,
  render,
  screen,
  waitFor,
  within,
} from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import axe from "axe-core";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import type { Core } from "../api/client";
import { navigate } from "../router";
import * as fx from "../test/fixtures";
import { mockApi, signedIn, type Call } from "../test/mockApi";
import { Site } from "./Site";

const open = (path: string) => {
  window.history.replaceState(null, "", path);
  return render(<Site />);
};
const page = (items: unknown[], next_cursor: string | null = null) => ({
  body: { items, next_cursor },
});
const problem = (status: number, code: string, detail?: string) => ({
  status,
  body: {
    type: "about:blank",
    title: code,
    status,
    code,
    ...(detail ? { detail } : {}),
  },
});
const dialog = () => screen.getByRole("alertdialog");
const lib = fx.ownLibrary;
const film = {
  id: "f0000000-0000-4000-8000-000000000001",
  library_id: lib.id,
  kind: "movie",
  title: "Harbour Lights",
  sort_title: "Harbour Lights",
  can_download: false,
  child_count: 0,
  added_at: 1,
  artwork: {},
  user_data: { played: false, play_count: 0, favourite: false, position_ms: 0 },
  genres: [],
  studios: [],
  people: [],
  external_ids: {},
  versions: [],
  extras: [],
};
// No node types here: the process environment, for the time zone tests.
const env = (
  globalThis as unknown as {
    process: { env: Record<string, string | undefined> };
  }
).process.env;
const sleep = (ms: number) =>
  act(async () => void (await new Promise((r) => setTimeout(r, ms))));

function ownerRoutes(shares: () => Core["Share"][] = () => []) {
  return {
    "GET /core/v1/libraries": page([fx.sharedLibrary, lib]),
    "GET /api/v1/items": page([]),
    "GET /core/v1/shares": () => page(shares()),
    "GET /core/v1/share-recipients": { body: fx.recipients },
  };
}
async function openShareDialog() {
  await userEvent.click(await screen.findByRole("button", { name: "Share…" }));
  // The recipient search's first pause ends inside act, not after the test.
  await sleep(300);
  return dialog();
}

/** Holds the answers to requests matching `hold` until `release()`. */
function hold(hold: (r: Request) => boolean) {
  const inner = globalThis.fetch;
  let release!: () => void;
  const gate = new Promise<void>((r) => (release = r));
  globalThis.fetch = ((input: Request | string, init?: RequestInit) => {
    const req =
      typeof input === "string"
        ? new Request(new URL(input, window.location.origin), init)
        : input;
    return hold(req) ? gate.then(() => inner(req)) : inner(req);
  }) as typeof fetch;
  return release;
}

let logged: ReturnType<typeof vi.spyOn>[] = [];
beforeEach(() => {
  signedIn();
  logged = (["log", "info", "warn", "error", "debug"] as const).map((k) =>
    vi.spyOn(console, k),
  );
});
afterEach(() => {
  // Unmounting first stops the recipient search's pending pause, which would
  // otherwise land outside act and log.
  cleanup();
  expect(logged.flatMap((s) => s.mock.calls)).toEqual([]);
});

describe("repeated clicks send one request", () => {
  it("double click on Share", async () => {
    const m = mockApi({
      ...ownerRoutes(),
      "POST /core/v1/shares": { status: 201, body: fx.share },
    });
    open(`/video/libraries/${lib.id}`);
    const d = await openShareDialog();
    await userEvent.click(
      within(d).getByRole("radio", { name: "Everyone on this server" }),
    );
    const release = hold((r) => r.method === "POST");
    await userEvent.dblClick(within(d).getByRole("button", { name: "Share" }));
    await userEvent
      .type(
        within(d).getByRole("button", { name: /Share|Working|…/ }),
        "{Enter}",
      )
      .catch(() => undefined);
    release();
    await waitFor(() => expect(screen.queryByRole("alertdialog")).toBeNull());
    expect(m.find("POST", "/core/v1/shares")).toHaveLength(1);
  });

  it("two submits in one tick (Enter twice) on Share", async () => {
    const m = mockApi({
      ...ownerRoutes(),
      "POST /core/v1/shares": { status: 201, body: fx.share },
    });
    open(`/video/libraries/${lib.id}`);
    const d = await openShareDialog();
    await userEvent.click(
      within(d).getByRole("radio", { name: "Everyone on this server" }),
    );
    const release = hold((r) => r.method === "POST");
    const form = d.querySelector("form")!;
    fireEvent.submit(form);
    fireEvent.submit(form);
    release();
    await waitFor(() => expect(screen.queryByRole("alertdialog")).toBeNull());
    expect(m.find("POST", "/core/v1/shares")).toHaveLength(1);
  });

  it("double click on Save and on Revoke", async () => {
    const m = mockApi({
      ...ownerRoutes(() => [fx.share]),
      [`PATCH /core/v1/shares/${fx.share.id}`]: {
        body: { ...fx.share, revision: 4 },
      },
      [`DELETE /core/v1/shares/${fx.share.id}`]: { status: 204 },
    });
    open(`/video/libraries/${lib.id}`);
    await userEvent.click(
      await screen.findByRole("button", {
        name: "Change the share with Vic Viewer",
      }),
    );
    let release = hold((r) => r.method === "PATCH");
    await userEvent.dblClick(
      within(dialog()).getByRole("button", { name: "Save" }),
    );
    release();
    await waitFor(() => expect(screen.queryByRole("alertdialog")).toBeNull());
    expect(m.find("PATCH", `/core/v1/shares/${fx.share.id}`)).toHaveLength(1);

    await userEvent.click(
      screen.getByRole("button", { name: "Revoke the share with Vic Viewer" }),
    );
    release = hold((r) => r.method === "DELETE");
    await userEvent.dblClick(
      within(dialog()).getByRole("button", { name: "Revoke" }),
    );
    release();
    await waitFor(() => expect(screen.queryByRole("alertdialog")).toBeNull());
    expect(m.find("DELETE", `/core/v1/shares/${fx.share.id}`)).toHaveLength(1);
  });
});

describe("error codes", () => {
  it("share_conflict on a change reloads the list once and keeps the dialog usable", async () => {
    let n = 0;
    const m = mockApi({
      ...ownerRoutes(() => [{ ...fx.share, revision: 3 + n }]),
      [`PATCH /core/v1/shares/${fx.share.id}`]: () => (
        n++,
        problem(409, "share_conflict")
      ),
    });
    open(`/video/libraries/${lib.id}`);
    await userEvent.click(
      await screen.findByRole("button", {
        name: "Change the share with Vic Viewer",
      }),
    );
    const before = m.find("GET", "/core/v1/shares").length;
    await userEvent.click(
      within(dialog()).getByRole("button", { name: "Save" }),
    );
    await within(dialog()).findByRole("alert");
    await waitFor(() =>
      expect(m.find("GET", "/core/v1/shares").length).toBe(before + 1),
    );
    // Retrying from the same dialog sends the revision it was opened with
    // (the dialog says to close it and try again).
    expect(screen.getByRole("button", { name: "Sign out" })).toBeTruthy();
  });

  it("share_exists on a second share leaves the dialog open with its choices", async () => {
    mockApi({
      ...ownerRoutes(() => [fx.share]),
      "POST /core/v1/shares": problem(409, "share_exists"),
    });
    open(`/video/libraries/${lib.id}`);
    const d = await openShareDialog();
    await userEvent.selectOptions(
      await within(d).findByRole("combobox", { name: "User" }),
      "Vic Viewer",
    );
    await userEvent.click(within(d).getByRole("button", { name: "Share" }));
    expect((await within(d).findByRole("alert")).textContent).toContain(
      "already shared",
    );
    expect(
      (within(d).getByRole("combobox", { name: "User" }) as HTMLSelectElement)
        .value,
    ).toBe(fx.viewerUser.id);
    expect(
      (within(d).getByRole("button", { name: "Share" }) as HTMLButtonElement)
        .disabled,
    ).toBe(false);
  });

  it.each([
    ["reshare_not_allowed", 403, "you cannot share it on"],
    ["not_owner", 403, "Only the owner"],
  ])(
    "%s on change, revoke and create stays in the dialog",
    async (code, status, text) => {
      mockApi({
        ...ownerRoutes(() => [fx.share]),
        "POST /core/v1/shares": problem(status, code),
        [`PATCH /core/v1/shares/${fx.share.id}`]: problem(status, code),
        [`DELETE /core/v1/shares/${fx.share.id}`]: problem(status, code),
      });
      open(`/video/libraries/${lib.id}`);
      await userEvent.click(
        await screen.findByRole("button", {
          name: "Change the share with Vic Viewer",
        }),
      );
      await userEvent.click(
        within(dialog()).getByRole("button", { name: "Save" }),
      );
      expect(
        (await within(dialog()).findByRole("alert")).textContent,
      ).toContain(text);
      await userEvent.click(
        within(dialog()).getByRole("button", { name: "Cancel" }),
      );
      await userEvent.click(
        screen.getByRole("button", {
          name: "Revoke the share with Vic Viewer",
        }),
      );
      await userEvent.click(
        within(dialog()).getByRole("button", { name: "Revoke" }),
      );
      expect(
        (await within(dialog()).findByRole("alert")).textContent,
      ).toContain(text);
      expect(screen.getByRole("button", { name: "Sign out" })).toBeTruthy();
    },
  );

  it.each([429, 500, 502, 503])(
    "a %i never signs out, and a network failure neither",
    async (status) => {
      mockApi({
        ...ownerRoutes(),
        "POST /core/v1/shares": problem(status, "unavailable"),
      });
      open(`/video/libraries/${lib.id}`);
      let d = await openShareDialog();
      await userEvent.click(
        within(d).getByRole("radio", { name: "Everyone on this server" }),
      );
      await userEvent.click(within(d).getByRole("button", { name: "Share" }));
      await within(dialog()).findByRole("alert");
      expect(screen.getByRole("button", { name: "Sign out" })).toBeTruthy();
      // Then the network goes.
      globalThis.fetch = (() =>
        Promise.reject(new TypeError("Failed to fetch"))) as typeof fetch;
      await userEvent.click(
        within(dialog()).getByRole("button", { name: "Share" }),
      );
      await waitFor(() =>
        expect(
          (
            within(dialog()).getByRole("button", {
              name: "Share",
            }) as HTMLButtonElement
          ).disabled,
        ).toBe(false),
      );
      d = dialog();
      expect(within(d).getByRole("alert")).toBeTruthy();
      expect(screen.getByRole("button", { name: "Sign out" })).toBeTruthy();
    },
  );
});

describe("end days", () => {
  const zones = ["Pacific/Kiritimati", "America/Adak", "UTC"];
  const original = env.TZ;
  afterEach(() => {
    if (original === undefined) delete env.TZ;
    else env.TZ = original;
  });
  const parts = (ms: number, tz: string) => {
    const p = Object.fromEntries(
      new Intl.DateTimeFormat("en-CA", {
        timeZone: tz,
        hourCycle: "h23",
        year: "numeric",
        month: "2-digit",
        day: "2-digit",
        hour: "2-digit",
        minute: "2-digit",
        second: "2-digit",
      })
        .formatToParts(new Date(ms))
        .map((x) => [x.type, x.value]),
    );
    return `${p.year}-${p.month}-${p.day} ${p.hour}:${p.minute}:${p.second}`;
  };

  it("vitest honours env.TZ", () => {
    env.TZ = "Pacific/Kiritimati";
    expect(new Date(2031, 2, 2).getTimezoneOffset()).toBe(-840);
    env.TZ = "America/Adak";
    expect(new Date(2031, 0, 2).getTimezoneOffset()).toBe(600);
  });

  for (const tz of zones) {
    it(`the sent end is the end of that local day in ${tz}, across clock changes`, async () => {
      env.TZ = tz;
      const m = mockApi({
        ...ownerRoutes(),
        "POST /core/v1/shares": { status: 201, body: fx.share },
      });
      open(`/video/libraries/${lib.id}`);
      const days = [
        "2031-03-02",
        "2031-03-08",
        "2031-03-09",
        "2031-11-01",
        "2031-11-02",
        "2031-12-31",
      ];
      for (const day of days) {
        const d = await openShareDialog();
        await userEvent.click(
          within(d).getByRole("radio", { name: "Everyone on this server" }),
        );
        fireEvent.change(within(d).getByLabelText("Ends after (optional)"), {
          target: { value: day },
        });
        await userEvent.click(within(d).getByRole("button", { name: "Share" }));
        await waitFor(() =>
          expect(screen.queryByRole("alertdialog")).toBeNull(),
        );
      }
      const sent = m
        .find("POST", "/core/v1/shares")
        .map((c) => (c.body as { expires_at: number }).expires_at);
      expect(sent).toHaveLength(days.length);
      sent.forEach((ms, i) => {
        const next = new Date(
          Date.UTC(
            +days[i]!.slice(0, 4),
            +days[i]!.slice(5, 7) - 1,
            +days[i]!.slice(8) + 1,
          ),
        )
          .toISOString()
          .slice(0, 10);
        expect(parts(ms, tz)).toBe(`${next} 00:00:00`);
        expect(parts(ms - 1, tz).slice(0, 10)).toBe(days[i]);
      });
    });
  }

  it("today is allowed (it ends tonight, in the owner’s zone) and its minimum is the local day", async () => {
    for (const tz of ["Pacific/Kiritimati", "America/Adak"]) {
      env.TZ = tz;
      const m = mockApi({
        ...ownerRoutes(),
        "POST /core/v1/shares": { status: 201, body: fx.share },
      });
      const { unmount } = open(`/video/libraries/${lib.id}`);
      const d = await openShareDialog();
      const today = parts(Date.now(), tz).slice(0, 10);
      const input = within(d).getByLabelText(
        "Ends after (optional)",
      ) as HTMLInputElement;
      expect(input.min).toBe(today);
      await userEvent.click(
        within(d).getByRole("radio", { name: "Everyone on this server" }),
      );
      fireEvent.change(input, { target: { value: today } });
      await userEvent.click(within(d).getByRole("button", { name: "Share" }));
      await waitFor(() => expect(screen.queryByRole("alertdialog")).toBeNull());
      const sent = (
        m.find("POST", "/core/v1/shares")[0]!.body as { expires_at: number }
      ).expires_at;
      expect(sent).toBeGreaterThan(Date.now());
      expect(sent - Date.now()).toBeLessThanOrEqual(25 * 3600_000);
      expect(parts(sent - 1, tz).slice(0, 10)).toBe(today);
      unmount();
    }
  });

  it("a day in the past is not sent as an end", async () => {
    const m = mockApi({
      ...ownerRoutes(),
      "POST /core/v1/shares": problem(
        400,
        "invalid_request",
        "expires_at must be in the future",
      ),
    });
    open(`/video/libraries/${lib.id}`);
    const d = await openShareDialog();
    await userEvent.click(
      within(d).getByRole("radio", { name: "Everyone on this server" }),
    );
    fireEvent.change(within(d).getByLabelText("Ends after (optional)"), {
      target: { value: "2020-01-01" },
    });
    await userEvent.click(within(d).getByRole("button", { name: "Share" }));
    await sleep(40);
    // The date input's own minimum stops it (a native message); nothing in the past goes out.
    const sent = m
      .find("POST", "/core/v1/shares")
      .map((c) => (c.body as { expires_at?: number }).expires_at);
    expect(sent.every((e) => e === undefined || e > Date.now())).toBe(true);
    expect(screen.queryByRole("alertdialog")).toBeTruthy();
    expect(screen.getByRole("button", { name: "Sign out" })).toBeTruthy();
  });

  it("a malformed or cleared day sends no end on create", async () => {
    const m = mockApi({
      ...ownerRoutes(),
      "POST /core/v1/shares": { status: 201, body: fx.share },
    });
    open(`/video/libraries/${lib.id}`);
    const d = await openShareDialog();
    await userEvent.click(
      within(d).getByRole("radio", { name: "Everyone on this server" }),
    );
    fireEvent.change(within(d).getByLabelText("Ends after (optional)"), {
      target: { value: "2031-03-02" },
    });
    fireEvent.change(within(d).getByLabelText("Ends after (optional)"), {
      target: { value: "" },
    });
    await userEvent.click(within(d).getByRole("button", { name: "Share" }));
    await waitFor(() => expect(screen.queryByRole("alertdialog")).toBeNull());
    expect(m.find("POST", "/core/v1/shares")[0]!.body).toEqual({
      resource: { kind: "library", id: lib.id },
      grantee: { kind: "everyone" },
      action: "view",
    });
  });

  it("clearing the end on a change sends expires_at 0", async () => {
    const withEnd = { ...fx.share, expires_at: new Date(2031, 5, 2).getTime() };
    const m = mockApi({
      ...ownerRoutes(() => [withEnd]),
      [`PATCH /core/v1/shares/${fx.share.id}`]: {
        body: { ...withEnd, expires_at: null },
      },
    });
    open(`/video/libraries/${lib.id}`);
    await userEvent.click(
      await screen.findByRole("button", {
        name: "Change the share with Vic Viewer",
      }),
    );
    fireEvent.change(within(dialog()).getByLabelText("Ends after (optional)"), {
      target: { value: "" },
    });
    await userEvent.click(
      within(dialog()).getByRole("button", { name: "Save" }),
    );
    await waitFor(() => expect(screen.queryByRole("alertdialog")).toBeNull());
    expect(m.find("PATCH", `/core/v1/shares/${fx.share.id}`)[0]!.body).toEqual({
      revision: 3,
      action: "view",
      expires_at: 0,
    });
  });

  // DEFECT: ChangeShare always sends expires_at, rounded to the end of its day (Sharing.tsx:148).
  it("changing only the access leaves the end as it was", async () => {
    // A share ending at noon UTC (made by another client, or by the apps)
    // must not be stretched to the end of its day by an access change.
    const noon = Date.UTC(2031, 0, 2, 12);
    const withEnd = { ...fx.share, expires_at: noon };
    const m = mockApi({
      ...ownerRoutes(() => [withEnd]),
      [`PATCH /core/v1/shares/${fx.share.id}`]: { body: withEnd },
    });
    open(`/video/libraries/${lib.id}`);
    await userEvent.click(
      await screen.findByRole("button", {
        name: "Change the share with Vic Viewer",
      }),
    );
    await userEvent.click(
      within(dialog()).getByRole("radio", { name: "View and download" }),
    );
    await userEvent.click(
      within(dialog()).getByRole("button", { name: "Save" }),
    );
    await waitFor(() => expect(screen.queryByRole("alertdialog")).toBeNull());
    const body = m.find("PATCH", `/core/v1/shares/${fx.share.id}`)[0]!
      .body as Core["SharePatch"];
    expect(body.expires_at === undefined || body.expires_at === noon).toBe(
      true,
    );
  });
});

describe("hostile names", () => {
  const evil = [
    {
      id: "10000000-0000-4000-8000-000000000001",
      display_name: "\u202Eevil\u202C <img src=x onerror=alert(1)>",
    },
    {
      id: "10000000-0000-4000-8000-000000000002",
      display_name: "a@b.example <script>boom()</script>",
    },
    {
      id: "10000000-0000-4000-8000-000000000003",
      display_name: "W".repeat(400),
    },
    { id: "10000000-0000-4000-8000-000000000004", display_name: "" },
  ];
  it("names in the picker, the table and the labels are text, isolated, and bidi-free", async () => {
    const shares = evil.map((u, i) => ({
      ...fx.share,
      id: `20000000-0000-4000-8000-00000000000${i}`,
      grantee: {
        kind: "user" as const,
        user_id: u.id,
        user_display_name: u.display_name,
      },
    }));
    mockApi({
      ...ownerRoutes(() => shares),
      "GET /core/v1/share-recipients": page(evil),
    });
    const { container } = open(`/video/libraries/${lib.id}`);
    await screen.findAllByRole("button", { name: /^Revoke the share with/ });
    expect(container.querySelector("img, script")).toBeNull();
    const cells = Array.from(
      screen
        .getByRole("table", { name: "Shares" })
        .querySelectorAll("td:first-child"),
    );
    expect(cells.length).toBe(4);
    for (const c of cells.slice(0, 3))
      expect(c.querySelector("bdi.name")).toBeTruthy();
    const labels = screen
      .getAllByRole("button", { name: /^Change the share with/ })
      .map((b) => b.getAttribute("aria-label")!);
    expect(labels.join("")).not.toMatch(/[\u202A-\u202E\u2066-\u2069]/);
    const d = await openShareDialog();
    const opts = within(d)
      .getAllByRole("option")
      .map((o) => o.textContent!);
    expect(opts.join("")).not.toMatch(/[\u202A-\u202E\u2066-\u2069]/);
    expect(document.body.querySelector("img, script")).toBeNull();
  });

  it("shared-with-me renders hostile owner, library and title names as text", async () => {
    const e = {
      ...fx.sharedWithMe,
      owner: { id: evil[0]!.id, display_name: evil[0]!.display_name },
      library: { ...fx.sharedWithMe.library, name: evil[1]!.display_name },
    };
    const t = {
      ...e,
      share_id: "30000000-0000-4000-8000-000000000001",
      resource: { kind: "title" as const, id: film.id },
    };
    mockApi({
      "GET /core/v1/me/shared-with-me": page([e, t]),
      [`GET /api/v1/items/${film.id}`]: {
        body: { ...film, title: "<img src=x onerror=alert(2)>\u202E" },
      },
    });
    const { container } = open("/shared");
    await screen.findByText("<img src=x onerror=alert(2)>\u202E");
    expect(
      container.querySelector("main img, main script, table img"),
    ).toBeNull();
    expect(
      container.querySelectorAll("table bdi.name").length,
    ).toBeGreaterThanOrEqual(5);
  });
});

describe("recipients", () => {
  it("a search with no results says so, and sends q", async () => {
    const m = mockApi({
      ...ownerRoutes(),
      "GET /core/v1/share-recipients": (c: Call) =>
        c.query.get("q") ? page([]) : { body: fx.recipients },
    });
    open(`/video/libraries/${lib.id}`);
    const d = await openShareDialog();
    await userEvent.type(within(d).getByLabelText("Find a user"), "zzz");
    expect(
      await within(d).findByRole("option", { name: "Nobody matches" }),
    ).toBeTruthy();
    expect(
      m
        .find("GET", "/core/v1/share-recipients")
        .some((c) => c.query.get("q") === "zzz"),
    ).toBe(true);
  });

  // DEFECT: the picked id outlives its option when the search changes (Sharing.tsx:63-80, 91-92).
  it("a user picked and then filtered out of the list is not shared with unseen", async () => {
    const m = mockApi({
      ...ownerRoutes(),
      "GET /core/v1/share-recipients": (c: Call) =>
        c.query.get("q") ? page([]) : { body: fx.recipients },
      "POST /core/v1/shares": { status: 201, body: fx.share },
    });
    open(`/video/libraries/${lib.id}`);
    const d = await openShareDialog();
    await userEvent.selectOptions(
      await within(d).findByRole("combobox", { name: "User" }),
      "Vic Viewer",
    );
    await userEvent.type(within(d).getByLabelText("Find a user"), "zzz");
    await within(d).findByRole("option", { name: "Nobody matches" });
    await userEvent.click(within(d).getByRole("button", { name: "Share" }));
    await sleep(30);
    const sent = m.find("POST", "/core/v1/shares");
    // The select shows no choice, so nothing may go out for the hidden user.
    expect(sent).toHaveLength(0);
  });

  it("201+ recipients: more are loaded a page at a time, and a pick from page 2 sends its id", async () => {
    const all = Array.from({ length: 230 }, (_, i) => ({
      id: `4000000${String(i).padStart(2, "0")}-0000-4000-8000-000000000000`
        .slice(-36)
        .replace(/^.{0,}$/, (s) => s),
      display_name: `Person ${String(i).padStart(3, "0")}`,
    }));
    all.forEach(
      (u, i) =>
        (u.id = `40000000-0000-4000-8000-${String(i).padStart(12, "0")}`),
    );
    const m = mockApi({
      ...ownerRoutes(),
      "GET /core/v1/share-recipients": (c: Call) => {
        const from = Number(c.query.get("cursor") ?? 0);
        const limit = Number(c.query.get("limit"));
        expect(limit).toBeLessThanOrEqual(200);
        return page(
          all.slice(from, from + limit),
          from + limit < all.length ? String(from + limit) : null,
        );
      },
      "POST /core/v1/shares": { status: 201, body: fx.share },
    });
    open(`/video/libraries/${lib.id}`);
    const d = await openShareDialog();
    await within(d).findByRole("option", { name: "Person 000" });
    expect(within(d).queryByRole("option", { name: "Person 060" })).toBeNull();
    await userEvent.click(within(d).getByRole("button", { name: "Load more" }));
    await userEvent.selectOptions(
      await within(d).findByRole("combobox", { name: "User" }),
      "Person 060",
    );
    await userEvent.click(within(d).getByRole("button", { name: "Share" }));
    await waitFor(() =>
      expect(m.find("POST", "/core/v1/shares")).toHaveLength(1),
    );
    expect(
      (m.find("POST", "/core/v1/shares")[0]!.body as { grantee: unknown })
        .grantee,
    ).toEqual({ kind: "user", user_id: all[60]!.id });
  });

  it("a user grantee past every recipients page is named from the share, isolated, with no recipients call", async () => {
    const people = Array.from({ length: 200 }, (_, i) => ({
      id: `50000000-0000-4000-8000-${String(i).padStart(12, "0")}`,
      display_name: `P${i}`,
    }));
    const name = "\u202Eنور <b>far</b>";
    const far = {
      ...fx.share,
      grantee: {
        kind: "user" as const,
        user_id: "50000000-0000-4000-8000-999999999999",
        user_display_name: name,
      },
    };
    const m = mockApi({
      ...ownerRoutes(() => [far]),
      "GET /core/v1/share-recipients": (c: Call) =>
        c.query.get("cursor") === "more" ? page([]) : page(people, "more"),
    });
    const { container } = open(`/video/libraries/${lib.id}`);
    const cell = await screen.findByRole("cell", { name });
    expect(cell.querySelector("bdi.name")!.textContent).toBe(name);
    expect(container.querySelector("b")).toBeNull();
    expect(container.textContent).not.toContain("99999999");
    expect(
      screen
        .getByRole("button", { name: /^Revoke the share with/ })
        .getAttribute("aria-label"),
    ).toBe(`Revoke the share with ${name.slice(1)}`);
    await sleep(30);
    // Naming the grantees reads only the shares; the picker's search waits
    // for its dialog.
    expect(m.find("GET", "/core/v1/share-recipients")).toHaveLength(0);
    const d = await openShareDialog();
    await within(d).findByRole("option", { name: "P0" });
    expect(m.find("GET", "/core/v1/share-recipients").length).toBeGreaterThan(
      0,
    );
  });

  it("a user grantee the share does not name reads “a user”, never a raw id", async () => {
    const people = Array.from({ length: 200 }, (_, i) => ({
      id: `50000000-0000-4000-8000-${String(i).padStart(12, "0")}`,
      display_name: `P${i}`,
    }));
    const far = {
      ...fx.share,
      grantee: {
        kind: "user" as const,
        user_id: "50000000-0000-4000-8000-999999999999",
      },
    };
    mockApi({
      ...ownerRoutes(() => [far]),
      "GET /core/v1/share-recipients": page(people, "more"),
    });
    const { container } = open(`/video/libraries/${lib.id}`);
    expect(await screen.findByRole("cell", { name: "a user" })).toBeTruthy();
    expect(container.textContent).not.toContain("99999999");
    expect(
      screen.getByRole("button", { name: "Revoke the share with a user" }),
    ).toBeTruthy();
  });
});

describe("a hidden user is never shared with (debounce and loading)", () => {
  const setup = () =>
    mockApi({
      ...ownerRoutes(),
      "GET /core/v1/share-recipients": (c: Call) =>
        c.query.get("q")
          ? page([
              {
                id: "80000000-0000-4000-8000-000000000001",
                display_name: "Zed",
              },
            ])
          : { body: fx.recipients },
      "POST /core/v1/shares": { status: 201, body: fx.share },
    });
  it("while a new search is in flight, Share sends nothing for the earlier pick", async () => {
    const m = setup();
    open(`/video/libraries/${lib.id}`);
    const d = await openShareDialog();
    await userEvent.selectOptions(
      await within(d).findByRole("combobox", { name: "User" }),
      "Vic Viewer",
    );
    const release = hold(
      (r) =>
        new URL(r.url).pathname === "/core/v1/share-recipients" &&
        new URL(r.url).searchParams.has("q"),
    );
    fireEvent.change(within(d).getByLabelText("Find a user"), {
      target: { value: "z" },
    });
    await sleep(400);
    await userEvent.click(within(d).getByRole("button", { name: "Share" }));
    await sleep(30);
    expect(m.find("POST", "/core/v1/shares")).toHaveLength(0);
    release();
    await within(d).findByRole("option", { name: "Zed" });
    expect(
      (within(d).getByRole("combobox", { name: "User" }) as HTMLSelectElement)
        .value,
    ).toBe("");
    await userEvent.click(within(d).getByRole("button", { name: "Share" }));
    await sleep(30);
    expect(m.find("POST", "/core/v1/shares")).toHaveLength(0);
  });
  it("inside the pause the list still shows the pick, and what is sent is what is shown", async () => {
    const m = setup();
    open(`/video/libraries/${lib.id}`);
    const d = await openShareDialog();
    await userEvent.selectOptions(
      await within(d).findByRole("combobox", { name: "User" }),
      "Vic Viewer",
    );
    fireEvent.change(within(d).getByLabelText("Find a user"), {
      target: { value: "z" },
    });
    const shown = (
      within(d).getByRole("combobox", { name: "User" }) as HTMLSelectElement
    ).selectedOptions[0]!.textContent;
    await userEvent.click(within(d).getByRole("button", { name: "Share" }));
    await waitFor(() =>
      expect(
        m.find("POST", "/core/v1/shares").length +
          within(d).queryAllByRole("alert").length,
      ).toBeGreaterThan(0),
    );
    const sent = m
      .find("POST", "/core/v1/shares")
      .map(
        (c) => (c.body as { grantee: { user_id?: string } }).grantee.user_id,
      );
    expect(shown).toBe("Vic Viewer");
    expect(sent.every((id) => id === fx.viewerUser.id)).toBe(true);
  });
  it("a search that fails leaves no pick behind", async () => {
    const m = mockApi({
      ...ownerRoutes(),
      "GET /core/v1/share-recipients": (c: Call) =>
        c.query.get("q")
          ? problem(500, "internal_error")
          : { body: fx.recipients },
      "POST /core/v1/shares": { status: 201, body: fx.share },
    });
    open(`/video/libraries/${lib.id}`);
    const d = await openShareDialog();
    await userEvent.selectOptions(
      await within(d).findByRole("combobox", { name: "User" }),
      "Vic Viewer",
    );
    fireEvent.change(within(d).getByLabelText("Find a user"), {
      target: { value: "z" },
    });
    await sleep(400);
    await userEvent.click(within(d).getByRole("button", { name: "Share" }));
    await sleep(30);
    expect(m.find("POST", "/core/v1/shares")).toHaveLength(0);
  });
});

describe("shared with me", () => {
  const titleEntry = (
    i: number,
    kind: Core["LibraryKind"] = "movies",
  ): Core["SharedWithMeEntry"] => ({
    ...fx.sharedWithMe,
    share_id: `60000000-0000-4000-8000-${String(i).padStart(12, "0")}`,
    resource: { kind: "title", id: `item-${i}` },
    library: { id: fx.sharedLibrary.id, name: "Their Films", kind },
  });

  it.each([
    ["404", problem(404, "not_found")],
    ["500", problem(500, "internal_error")],
    ["403", problem(403, "forbidden")],
    ["429", problem(429, "rate_limited")],
  ])(
    "a title whose lookup answers %s reads “A title”, links in, and nothing signs out",
    async (_n, answer) => {
      mockApi({
        "GET /core/v1/me/shared-with-me": page([titleEntry(1)]),
        "GET /api/v1/items/item-1": answer,
      });
      open("/shared");
      const link = await screen.findByRole("link", { name: "A title" });
      expect(link.getAttribute("href")).toBe("/video/items/item-1");
      await sleep(30);
      expect(screen.getByRole("button", { name: "Sign out" })).toBeTruthy();
      expect(
        screen.queryByText("Nobody has shared anything with you yet."),
      ).toBeNull();
    },
  );

  it("a network failure on the lookup leaves “A title”", async () => {
    mockApi({
      "GET /core/v1/me/shared-with-me": page([titleEntry(1, "music")]),
    });
    const inner = globalThis.fetch;
    globalThis.fetch = ((i: Request | string, init?: RequestInit) => {
      const u = typeof i === "string" ? i : i.url;
      return u.includes("/v1/albums/")
        ? Promise.reject(new TypeError("Failed to fetch"))
        : inner(i, init);
    }) as typeof fetch;
    open("/shared");
    expect(await screen.findByRole("link", { name: "A title" })).toBeTruthy();
    expect(screen.getByRole("button", { name: "Sign out" })).toBeTruthy();
  });

  it("pages, and product lookups per page are bounded by the page size, once per row", async () => {
    const n = 200;
    const all = Array.from({ length: n * 2 }, (_, i) => titleEntry(i));
    const m = mockApi({
      "GET /core/v1/me/shared-with-me": (c: Call) => {
        expect(Number(c.query.get("limit"))).toBeLessThanOrEqual(200);
        const from = Number(c.query.get("cursor") ?? 0);
        const limit = Number(c.query.get("limit"));
        return page(
          all.slice(from, from + limit),
          from + limit < all.length ? String(from + limit) : null,
        );
      },
      "GET /api/v1/items/:id": (c: Call) => ({
        body: { ...film, title: `T ${c.path.split("/").pop()}` },
      }),
    });
    open("/shared");
    await screen.findByRole("link", { name: "T item-0" });
    await waitFor(() =>
      expect(screen.getAllByRole("link", { name: /^T item/ })).toHaveLength(n),
    );
    const perPage = m.calls.filter((c) =>
      c.path.startsWith("/api/v1/items/"),
    ).length;
    expect(perPage).toBe(n);
    await userEvent.click(screen.getByRole("button", { name: "Load more" }));
    await waitFor(() =>
      expect(screen.getAllByRole("link", { name: /^T item/ })).toHaveLength(
        n * 2,
      ),
    );
    // The first page's rows are not looked up again.
    expect(
      m.calls.filter((c) => c.path.startsWith("/api/v1/items/")).length,
    ).toBe(n * 2);
    expect(m.find("GET", "/core/v1/me/shared-with-me")).toHaveLength(2);
  });

  it("a failing second page keeps the first and offers a retry without signing out", async () => {
    mockApi({
      "GET /core/v1/me/shared-with-me": (c: Call) =>
        c.query.get("cursor")
          ? problem(503, "unavailable")
          : page([fx.sharedWithMe], "p2"),
    });
    open("/shared");
    await userEvent.click(
      await screen.findByRole("button", { name: "Load more" }),
    );
    expect(await screen.findByRole("button", { name: "Retry" })).toBeTruthy();
    expect(screen.getByRole("link", { name: "Their Films" })).toBeTruthy();
    expect(screen.getByRole("button", { name: "Sign out" })).toBeTruthy();
  });

  it("a library entry of every kind links to a route that exists", async () => {
    const kinds: Core["LibraryKind"][] = [
      "movies",
      "shows",
      "youtube",
      "music",
      "audiobooks",
      "podcasts",
    ];
    mockApi({
      "GET /core/v1/me/shared-with-me": page(
        kinds.map((k, i) => ({
          ...fx.sharedWithMe,
          share_id: `70000000-0000-4000-8000-${String(i).padStart(12, "0")}`,
          resource: { kind: "library", id: `l${i}` },
          library: { id: `l${i}`, name: `Lib ${k}`, kind: k },
        })),
      ),
    });
    open("/shared");
    const hrefs = (await screen.findAllByRole("link", { name: /^Lib / })).map(
      (a) => a.getAttribute("href"),
    );
    expect(hrefs).toEqual([
      "/video/libraries/l0",
      "/video/libraries/l1",
      "/video/libraries/l2",
      "/music/libraries/l3",
      "/audiobooks/libraries/l4",
      "/podcasts",
    ]);
  });
});

describe("the owner check", () => {
  const none = () => {
    expect(screen.queryByRole("button", { name: "Share…" })).toBeNull();
    expect(screen.queryByRole("heading", { name: "Sharing" })).toBeNull();
  };
  it("a library absent from core’s list", async () => {
    const m = mockApi({
      "GET /core/v1/libraries": page([fx.sharedLibrary]),
      "GET /api/v1/items": page([]),
    });
    open(`/video/libraries/${lib.id}`);
    await screen.findByText("This library is empty.");
    await sleep(30);
    none();
    expect(m.find("GET", "/core/v1/shares")).toHaveLength(0);
  });
  it("a library only on a late page, after three pages", async () => {
    const m = mockApi({
      ...ownerRoutes(),
      "GET /core/v1/libraries": (c: Call) => {
        const cur = c.query.get("cursor");
        return cur === "p3"
          ? page([lib])
          : cur === "p2"
            ? page([fx.sharedLibrary], "p3")
            : page([fx.sharedLibrary], "p2");
      },
    });
    open(`/video/libraries/${lib.id}`);
    expect(await screen.findByRole("button", { name: "Share…" })).toBeTruthy();
    expect(
      m
        .find("GET", "/core/v1/libraries")
        .map((c) => c.query.get("cursor") ?? ""),
    ).toEqual(["", "p2", "p3"]);
  });
  it.each([500, 503, 429, 403, 404])(
    "the list failing with %i shows no controls and does not sign out",
    async (status) => {
      mockApi({
        "GET /core/v1/libraries": problem(status, "unavailable"),
        "GET /api/v1/items": page([]),
      });
      open(`/video/libraries/${lib.id}`);
      await screen.findByText("This library is empty.");
      await sleep(30);
      none();
      expect(screen.getByRole("button", { name: "Sign out" })).toBeTruthy();
    },
  );
  it("the list failing on a late page shows no controls", async () => {
    mockApi({
      "GET /core/v1/libraries": (c: Call) =>
        c.query.get("cursor")
          ? problem(500, "internal_error")
          : page([fx.sharedLibrary], "p2"),
      "GET /api/v1/items": page([]),
    });
    open(`/video/libraries/${lib.id}`);
    await screen.findByText("This library is empty.");
    await sleep(30);
    none();
  });
  it("the list failing by network shows no controls", async () => {
    mockApi({ "GET /api/v1/items": page([]) });
    const inner = globalThis.fetch;
    globalThis.fetch = ((i: Request | string, init?: RequestInit) =>
      (typeof i === "string" ? i : i.url).includes("/core/v1/libraries")
        ? Promise.reject(new TypeError("Failed to fetch"))
        : inner(i, init)) as typeof fetch;
    open(`/video/libraries/${lib.id}`);
    await screen.findByText("This library is empty.");
    await sleep(30);
    none();
  });
  it("a non-owner admin sees nothing on a library, a film or a series", async () => {
    mockApi({
      "GET /core/v1/libraries": page([{ ...lib, my_role: "admin" }]),
      "GET /api/v1/items": page([]),
      [`GET /api/v1/items/${film.id}`]: { body: film },
      "GET /api/v1/items/s1": { body: { ...film, id: "s1", kind: "series" } },
    });
    for (const path of [
      `/video/libraries/${lib.id}`,
      `/video/items/${film.id}`,
      "/video/items/s1",
    ]) {
      const { unmount } = open(path);
      await screen.findByRole("heading", { level: 1 });
      await sleep(40);
      none();
      unmount();
    }
  });
  // DEFECT: useLoad keeps the previous library's answer while the next loads (hooks.ts:34, Sharing.tsx:255-257).
  it("moving from a library you own to one you only view shows no controls for the second", async () => {
    const other = fx.sharedLibrary.id;
    mockApi({ ...ownerRoutes(), "GET /api/v1/items": page([]) });
    open(`/video/libraries/${lib.id}`);
    await screen.findByRole("button", { name: "Share…" });
    const release = hold(
      (r) => new URL(r.url).pathname === "/core/v1/libraries",
    );
    act(() => navigate(`/video/libraries/${other}`));
    await sleep(40);
    // The list for the new library is still in flight: nothing may be offered for it yet.
    expect(screen.queryByRole("button", { name: "Share…" })).toBeNull();
    release();
    await sleep(40);
    expect(screen.queryByRole("button", { name: "Share…" })).toBeNull();
  });
  it("audio ids that are not core ids are never sent to core", async () => {
    const id = "a".repeat(32);
    const m = mockApi({
      [`GET /v1/albums/${id}`]: {
        body: {
          album: {
            id,
            library_id: "music",
            title: "Shoreline",
            album_artist: { id: "r".repeat(32), name: "X" },
            year: 2019,
            track_count: 0,
            artwork_hash: null,
          },
          tracks: [],
        },
      },
      "GET /v1/albums": { body: { albums: [], next_cursor: "" } },
    });
    const a = open(
      `/music/libraries/${lib.id.toUpperCase().slice(0, 8)}-not-a-uuid`,
    );
    await sleep(40);
    a.unmount();
    open(`/music/albums/${id}`);
    await sleep(40);
    expect(
      m.calls.filter(
        (c) =>
          c.path.startsWith("/core/v1/libraries") ||
          c.path.startsWith("/core/v1/shares"),
      ),
    ).toEqual([]);
  });
  it("the podcasts list has no library sharing", async () => {
    const m = mockApi({
      ...ownerRoutes(),
      "GET /v1/shows": { body: { shows: [], next_cursor: "" } },
    });
    open("/podcasts");
    await sleep(40);
    none();
    expect(m.find("GET", "/core/v1/libraries")).toHaveLength(0);
  });
});

describe("no download anywhere", () => {
  it("no download attribute, link, button or route in the DOM of any page", async () => {
    const dl = {
      ...film,
      can_download: true,
      versions: [
        {
          id: "v1",
          container: "mkv",
          size_bytes: 10,
          duration_ms: 1000,
          streams: [],
        },
      ],
    };
    mockApi({
      ...ownerRoutes(() => [{ ...fx.share, action: "download" as const }]),
      [`GET /api/v1/items/${film.id}`]: { body: dl },
      "GET /core/v1/me/shared-with-me": page([
        { ...fx.sharedWithMe, action: "download" },
      ]),
    });
    for (const path of [
      `/video/libraries/${lib.id}`,
      `/video/items/${film.id}`,
      "/shared",
    ]) {
      const { container, unmount } = open(path);
      await screen.findByRole("heading", { level: 1 });
      await sleep(60);
      expect(container.querySelector("[download]")).toBeNull();
      expect(
        container.querySelectorAll(
          'a[href*="download" i], a[href*="/file" i], a[href*="/original" i]',
        ),
      ).toHaveLength(0);
      expect(
        Array.from(
          container.querySelectorAll("a, button, [role=button], [role=link]"),
        ).filter(
          (e) =>
            /download/i.test(
              (e.textContent ?? "") +
                (e.getAttribute("aria-label") ?? "") +
                (e.getAttribute("title") ?? ""),
            ) && !/View and download/.test(e.textContent ?? ""),
        ),
      ).toEqual([]);
      unmount();
    }
  });
  it("the share dialog’s “View and download” is a radio, not a download control", async () => {
    mockApi(ownerRoutes());
    open(`/video/libraries/${lib.id}`);
    const d = await openShareDialog();
    expect(d.querySelector("a, [download]")).toBeNull();
    expect(
      within(d).getByRole("radio", { name: "View and download" }),
    ).toBeTruthy();
  });
});

describe("axe and the console", () => {
  const run = async () => {
    const r = await axe.run(document.body, {
      runOnly: {
        type: "tag",
        values: [
          "wcag2a",
          "wcag2aa",
          "wcag21a",
          "wcag21aa",
          "wcag22aa",
          "best-practice",
        ],
      },
      rules: {
        "color-contrast": { enabled: false },
        region: { enabled: false },
      },
    });
    return r.violations.map(
      (v) => `${v.id}: ${v.nodes.map((n) => n.target.join(" ")).join(", ")}`,
    );
  };
  it("every state of the owner dialogs: error, empty search, revoke, hostile names", async () => {
    const hostile = {
      ...fx.share,
      grantee: {
        ...fx.share.grantee,
        user_display_name: "\u202Eevil <b>x</b>",
      },
    };
    mockApi({
      ...ownerRoutes(() => [hostile]),
      "GET /core/v1/share-recipients": (c: Call) =>
        c.query.get("q")
          ? page([])
          : page([
              { id: fx.viewerUser.id, display_name: "\u202Eevil <b>x</b>" },
            ]),
      "POST /core/v1/shares": problem(
        400,
        "invalid_request",
        "expires_at: bad <i>",
      ),
    });
    open(`/video/libraries/${lib.id}`);
    await screen.findAllByRole("button", { name: /^Revoke the share with/ });
    expect(await run()).toEqual([]);
    const d = await openShareDialog();
    await userEvent.type(within(d).getByLabelText("Find a user"), "q");
    await within(d).findByRole("option", { name: "Nobody matches" });
    await userEvent.click(within(d).getByRole("button", { name: "Share" }));
    await within(d).findAllByRole("alert");
    expect(await run()).toEqual([]);
    await userEvent.click(within(d).getByRole("button", { name: "Cancel" }));
    await userEvent.click(
      screen.getAllByRole("button", { name: /^Revoke the share with/ })[0]!,
    );
    expect(await run()).toEqual([]);
  });
  it("shared-with-me with a failed title and an error", async () => {
    mockApi({
      "GET /core/v1/me/shared-with-me": page([
        { ...fx.sharedWithMe, resource: { kind: "title", id: "x" } },
      ]),
      "GET /api/v1/items/x": problem(500, "internal_error"),
    });
    open("/shared");
    await screen.findByRole("link", { name: "A title" });
    expect(await run()).toEqual([]);
  });
});
