import { describe, it, expect } from "vitest";
import { canFindBetter, requesterApp } from "./findBetter";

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

describe("canFindBetter", () => {
  it("is true for an unfinished torrent an app asked for, stalled or not", () => {
    expect(canFindBetter({ requester: "prism", status: "downloading" })).toBe(true);
    expect(canFindBetter({ requester: "pilot", status: "paused" })).toBe(true);
    expect(canFindBetter({ requester: "pilot", status: "queued" })).toBe(true);
  });

  it("is false once the torrent has finished", () => {
    expect(canFindBetter({ requester: "prism", status: "completed" })).toBe(false);
    expect(canFindBetter({ requester: "prism", status: "seeding" })).toBe(false);
  });

  it("is false for a torrent added by hand", () => {
    expect(canFindBetter({ status: "downloading" })).toBe(false);
  });
});
