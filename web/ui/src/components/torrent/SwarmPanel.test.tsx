import { describe, it, expect } from "vitest";
import { swarmSummary, portLine, trackerHost } from "./SwarmPanel";
import type { SwarmInfo } from "@/api/torrents";

function swarm(over: Partial<SwarmInfo>): SwarmInfo {
  return {
    tracker_seeders: 0,
    tracker_leechers: 0,
    tracker_known: true,
    trackers_ok: 1,
    trackers_tried: 1,
    checked_at: "2026-12-02T12:00:00Z",
    trackers: [],
    found: 0,
    dialing: 0,
    connected: 0,
    connected_seeds: 0,
    incoming: 0,
    by_source: {},
    listen_port: 6881,
    announce_port: 6881,
    ...over,
  };
}

describe("swarmSummary", () => {
  it("puts the tracker count next to what Haul is connected to", () => {
    const text = swarmSummary(swarm({ tracker_seeders: 32, connected: 3, connected_seeds: 3 }));
    expect(text).toContain("Trackers report 32 seeders right now.");
    expect(text).toContain("Haul is connected to 3 peers (3 seeds).");
  });

  it("says unknown, not zero, when no tracker answered", () => {
    const text = swarmSummary(
      swarm({ tracker_known: false, trackers_ok: 0, trackers_tried: 4, connected: 1, connected_seeds: 1 }),
    );
    expect(text).toContain("None of the 4 trackers answered");
    expect(text).toContain("unknown");
    expect(text).not.toContain("no seeders");
  });

  it("handles a torrent with no scrapeable trackers", () => {
    const text = swarmSummary(swarm({ tracker_known: false, trackers_ok: 0, trackers_tried: 0 }));
    expect(text).toContain("no trackers that report counts");
  });

  it("uses the singular for one", () => {
    const text = swarmSummary(swarm({ tracker_seeders: 1, connected: 1, connected_seeds: 1 }));
    expect(text).toContain("1 seeder right now");
    expect(text).toContain("1 peer (1 seed)");
  });
});

describe("portLine", () => {
  it("names the forwarded port when it differs from the listen port", () => {
    const text = portLine(swarm({ announce_port: 29841, connected: 4, incoming: 2 }));
    expect(text).toContain("port 29841");
    expect(text).toContain("listens on 6881");
    expect(text).not.toContain("No peer has connected in");
  });

  it("flags connections that are all outgoing", () => {
    const text = portLine(swarm({ connected: 3, incoming: 0 }));
    expect(text).toContain("No peer has connected in yet");
  });

  it("stays quiet about incoming when nothing is connected", () => {
    expect(portLine(swarm({}))).toBe("Peers are told to connect on port 6881.");
  });
});

describe("trackerHost", () => {
  it("shortens a tracker URL to host and protocol", () => {
    expect(trackerHost("udp://tracker.opentrackr.org:1337/announce")).toBe("tracker.opentrackr.org:1337 (udp)");
    expect(trackerHost("https://tracker.example/announce?x=1")).toBe("tracker.example (https)");
    expect(trackerHost("nonsense")).toBe("nonsense");
  });
});
