import { render, screen, within } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { beforeEach, describe, expect, it, vi } from "vitest";
import { configureSession, type Core } from "../../api/client";
import * as fx from "../../test/fixtures";
import { mockApi, signedIn } from "../../test/mockApi";
import { Search } from "./Search";

const base = `/core/v1/admin/edges/${fx.edge.id}/search`;
const policy: Core["EdgePolicy"] = {
  ...fx.edgePolicy,
  services: {
    video: { mode: "serve", search: "edge" },
    music: { mode: "serve", search: "edge" },
  },
};
const edgeWith = (indexes: Core["EdgeIndexStatus"][]): Core["Edge"] => ({
  ...fx.edge,
  status: { ...fx.edge.status!, indexes },
});
const row = (svc: string) =>
  screen.getByRole("row", { name: new RegExp(`^${svc}`) });

describe("the edge search panel, hostile cases", () => {
  beforeEach(() => {
    configureSession("admin");
    signedIn();
  });

  it("sends one request for a double click on the confirm button", async () => {
    let release: () => void = () => {};
    const gate = new Promise<void>((r) => (release = r));
    const m = mockApi({ [`POST ${base}/video/rebuild`]: { status: 202 } });
    const orig = m.fn.getMockImplementation()!;
    m.fn.mockImplementation(async (...a) => {
      await gate;
      return orig(...a);
    });
    render(<Search edge={edgeWith([])} policy={policy} onChanged={() => {}} />);
    await userEvent.click(
      screen.getByRole("button", { name: "Rebuild video index" }),
    );
    const ok = within(screen.getByRole("alertdialog")).getByRole("button", {
      name: "Rebuild",
    });
    const before = m.fn.mock.calls.length;
    await userEvent.dblClick(ok);
    // The request is held open, so a second click would be a second fetch.
    expect(m.fn.mock.calls.length - before).toBe(1);
    expect(
      (
        within(screen.getByRole("alertdialog")).getByRole("button", {
          name: "Working…",
        }) as HTMLButtonElement
      ).disabled,
    ).toBe(true);
    release();
    await vi.waitFor(() =>
      expect(screen.queryByRole("alertdialog")).toBeNull(),
    );
    expect(m.find("POST", `${base}/video/rebuild`)).toHaveLength(1);
  });

  it("keeps the dialog open on 404 and 500, shows the error, and does not sign out", async () => {
    const m = mockApi({
      [`POST ${base}/video/rebuild`]: {
        status: 404,
        body: { code: "not_found", status: 404 },
      },
      [`DELETE ${base}/music`]: {
        status: 500,
        body: { code: "internal", status: 500 },
      },
    });
    const onChanged = vi.fn();
    render(
      <Search edge={edgeWith([])} policy={policy} onChanged={onChanged} />,
    );
    await userEvent.click(
      screen.getByRole("button", { name: "Rebuild video index" }),
    );
    await userEvent.click(
      within(screen.getByRole("alertdialog")).getByRole("button", {
        name: "Rebuild",
      }),
    );
    expect(
      await within(screen.getByRole("alertdialog")).findByRole("alert"),
    ).toBeTruthy();
    await userEvent.click(
      within(screen.getByRole("alertdialog")).getByRole("button", {
        name: "Cancel",
      }),
    );
    await userEvent.click(
      screen.getByRole("button", { name: "Drop music index" }),
    );
    await userEvent.click(
      within(screen.getByRole("alertdialog")).getByRole("button", {
        name: "Drop",
      }),
    );
    expect(
      await within(screen.getByRole("alertdialog")).findByRole("alert"),
    ).toBeTruthy();
    expect(onChanged).not.toHaveBeenCalled();
    expect(
      m.find("POST", "/core/v1/auth/refresh").length +
        m.find("POST", "/core/v1/auth/logout").length,
    ).toBe(0);
    expect(screen.getByRole("alertdialog")).toBeTruthy();
  });

  it("renders negative, huge and fractional-free numbers without NaN or a crash, and no document text", () => {
    render(
      <Search
        edge={edgeWith([
          { index: "video", state: "ready", documents: 0, applied_seq: 5, lag: -3, queries: 0 },
          {
            index: "music",
            state: "building",
            built_at: null,
            documents: 9007199254740991,
            applied_seq: 1,
            lag: 9007199254740990,
            queries: 1e9,
          },
          {
            index: "podcasts",
            state: "failed",
            documents: 1,
            applied_seq: 1,
            lag: 0,
            queries: 1,
          },
        ])}
        policy={policy}
        onChanged={() => {}}
      />,
    );
    expect(document.body.textContent).not.toMatch(
      /NaN|undefined|null|Infinity/,
    );
    expect(within(row("podcasts")).queryByRole("button")).toBeNull();
  });

  it("puts the service name in the path as one segment", async () => {
    const m = mockApi({ [`POST ${base}/video/rebuild`]: { status: 202 } });
    render(<Search edge={edgeWith([])} policy={policy} onChanged={() => {}} />);
    await userEvent.click(
      screen.getByRole("button", { name: "Rebuild video index" }),
    );
    await userEvent.click(
      within(screen.getByRole("alertdialog")).getByRole("button", {
        name: "Rebuild",
      }),
    );
    await vi.waitFor(() =>
      expect(m.find("POST", `${base}/video/rebuild`)).toHaveLength(1),
    );
  });

  it("does not log", async () => {
    const spies = (["log", "warn", "error", "info", "debug"] as const).map(
      (k) => vi.spyOn(console, k).mockImplementation(() => {}),
    );
    mockApi({
      [`DELETE ${base}/video`]: {
        status: 500,
        body: { code: "internal", status: 500 },
      },
    });
    render(
      <Search
        edge={edgeWith([
          { index: "video", state: "ready", documents: 1, applied_seq: 1, lag: 0, queries: 1 },
        ])}
        policy={policy}
        onChanged={() => {}}
      />,
    );
    await userEvent.click(
      screen.getByRole("button", { name: "Drop video index" }),
    );
    await userEvent.click(
      within(screen.getByRole("alertdialog")).getByRole("button", {
        name: "Drop",
      }),
    );
    await within(screen.getByRole("alertdialog")).findByRole("alert");
    spies.forEach((s) => expect(s).not.toHaveBeenCalled());
    spies.forEach((s) => s.mockRestore());
  });
});
