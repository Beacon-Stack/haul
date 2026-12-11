import { describe, it, expect } from "vitest";
import { isStalledNow, requesterApp } from "./findBetter";

describe("requesterApp", () => {
  it("names the app that asked for the torrent", () => {
    expect(requesterApp({ requester: "pilot" })).toBe("Pilot");
    expect(requesterApp({ requester: "prism" })).toBe("Prism");
  });

  it("is null for a torrent added by hand or by anything else", () => {
    expect(requesterApp({})).toBeNull();
    expect(requesterApp({ requester: "" })).toBeNull();
    expect(requesterApp({ requester: "sonarr" })).toBeNull();
  });
});

describe("isStalledNow", () => {
  it("is true while a download gets nothing", () => {
    expect(isStalledNow({ status: "downloading", stalled: true })).toBe(true);
  });

  it("is true once Haul gave up and paused the torrent", () => {
    expect(isStalledNow({ status: "paused", stalled: false, stalled_at: "2026-12-11T00:00:00Z" })).toBe(true);
  });

  it("is false for a healthy download, and for a finished torrent that is merely idle", () => {
    expect(isStalledNow({ status: "downloading", stalled: false })).toBe(false);
    expect(isStalledNow({ status: "seeding", stalled: true })).toBe(false);
    expect(isStalledNow({ status: "paused", stalled: false })).toBe(false);
  });
});
