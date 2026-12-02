import { RefreshCw } from "lucide-react";
import { toast } from "sonner";
import { useTorrentSwarm, useRecheckSwarm } from "@/api/torrents";
import type { SwarmInfo, SwarmTrackerResult } from "@/api/torrents";

// SwarmPanel answers "the indexer said 32 seeds, why am I connected to
// 3?". It lines up what trackers report right now, how many peers Haul
// has found, how many it is dialling and how many it is connected to,
// then lists every tracker's own answer or failure.

export default function SwarmPanel({ hash }: { hash: string }) {
  const { data: swarm, isLoading } = useTorrentSwarm(hash, true);
  const recheck = useRecheckSwarm(hash);

  if (!swarm) {
    return (
      <p style={mutedText}>{isLoading ? "Asking trackers…" : "No swarm information yet."}</p>
    );
  }

  return (
    <div style={{ display: "flex", flexDirection: "column", gap: 12 }}>
      <p style={{ margin: 0, fontSize: 13, color: "var(--color-text-secondary)", lineHeight: 1.5 }}>
        {swarmSummary(swarm)}
      </p>

      <div style={{ display: "grid", gridTemplateColumns: "repeat(auto-fit, minmax(130px, 1fr))", gap: 8 }}>
        <Stat
          label="Trackers report"
          value={swarm.tracker_known ? swarm.tracker_seeders.toLocaleString() : "?"}
          detail={
            swarm.tracker_known
              ? `seeders · ${swarm.tracker_leechers.toLocaleString()} downloading`
              : "no tracker answered"
          }
        />
        <Stat label="Found" value={swarm.found.toLocaleString()} detail="peer addresses" />
        <Stat label="Dialling" value={swarm.dialing.toLocaleString()} detail="connections opening" />
        <Stat
          label="Connected"
          value={swarm.connected.toLocaleString()}
          detail={`${swarm.connected_seeds} seeds · ${swarm.incoming} incoming`}
        />
      </div>

      <p style={mutedText}>{portLine(swarm)}</p>

      <div style={{ display: "flex", alignItems: "center", gap: 10 }}>
        <span style={{ ...mutedText, flex: 1 }}>
          {swarm.trackers_ok} of {swarm.trackers_tried} trackers answered
          {swarm.checked_at && swarm.trackers_tried > 0 ? ` · checked ${timeAgo(swarm.checked_at)}` : ""}
        </span>
        <button
          onClick={() =>
            recheck.mutate(undefined, { onError: (err) => toast.error((err as Error).message) })
          }
          disabled={recheck.isPending}
          style={recheckBtn}
        >
          <RefreshCw size={12} />
          {recheck.isPending ? "Checking…" : "Check again"}
        </button>
      </div>

      {swarm.trackers.length > 0 && (
        <div style={{ display: "flex", flexDirection: "column", gap: 4 }}>
          {swarm.trackers.map((tr) => (
            <TrackerRow key={tr.url} tracker={tr} />
          ))}
        </div>
      )}
    </div>
  );
}

// swarmSummary is the one-sentence reading of the numbers.
export function swarmSummary(s: SwarmInfo): string {
  const connected = `Haul is connected to ${plural(s.connected, "peer")}${
    s.connected > 0 ? ` (${plural(s.connected_seeds, "seed")})` : ""
  }`;
  if (!s.tracker_known) {
    return s.trackers_tried === 0
      ? `This torrent has no trackers that report counts. ${connected}, found through DHT and peer exchange.`
      : `None of the ${plural(s.trackers_tried, "tracker")} answered, so the size of the swarm is unknown. ${connected}.`;
  }
  if (s.tracker_seeders === 0) {
    return `Trackers report no seeders right now. ${connected}.`;
  }
  return `Trackers report ${plural(s.tracker_seeders, "seeder")} right now. ${connected}. A seeder is counted even when it is offline, behind a router that blocks connections, or has no free upload slots.`;
}

// portLine says which port peers are told to use, and flags the case
// where nobody has managed to connect in.
export function portLine(s: SwarmInfo): string {
  const port =
    s.announce_port !== s.listen_port
      ? `Peers are told to connect on port ${s.announce_port} (the VPN's forwarded port; Haul listens on ${s.listen_port}).`
      : `Peers are told to connect on port ${s.announce_port}.`;
  if (s.connected > 0 && s.incoming === 0) {
    return `${port} No peer has connected in yet: every connection is one Haul opened. If that never changes, the port may not be reachable from outside.`;
  }
  return port;
}

function plural(n: number, word: string): string {
  return `${n.toLocaleString()} ${word}${n === 1 ? "" : "s"}`;
}

function timeAgo(iso: string): string {
  const secs = Math.max(0, Math.round((Date.now() - new Date(iso).getTime()) / 1000));
  if (secs < 60) return "just now";
  const mins = Math.round(secs / 60);
  return `${mins} min ago`;
}

function Stat({ label, value, detail }: { label: string; value: string; detail: string }) {
  return (
    <div
      style={{
        padding: "10px 12px",
        background: "var(--color-bg-surface)",
        border: "1px solid var(--color-border-subtle)",
        borderRadius: 6,
      }}
    >
      <div style={{ fontSize: 10, fontWeight: 600, textTransform: "uppercase", letterSpacing: "0.05em", color: "var(--color-text-muted)" }}>
        {label}
      </div>
      <div style={{ fontSize: 20, fontWeight: 600, color: "var(--color-text-primary)", fontVariantNumeric: "tabular-nums" }}>
        {value}
      </div>
      <div style={{ fontSize: 11, color: "var(--color-text-muted)" }}>{detail}</div>
    </div>
  );
}

function TrackerRow({ tracker }: { tracker: SwarmTrackerResult }) {
  return (
    <div
      style={{
        display: "flex",
        alignItems: "center",
        gap: 10,
        padding: "6px 12px",
        background: "var(--color-bg-surface)",
        border: "1px solid var(--color-border-subtle)",
        borderRadius: 6,
        fontSize: 12,
      }}
    >
      <span
        aria-hidden
        style={{
          width: 7,
          height: 7,
          borderRadius: "50%",
          flexShrink: 0,
          background: tracker.ok ? "var(--color-success)" : "var(--color-danger)",
        }}
      />
      <span
        title={tracker.url}
        style={{
          flex: 1,
          minWidth: 0,
          color: "var(--color-text-secondary)",
          fontFamily: "var(--font-family-mono)",
          overflow: "hidden",
          textOverflow: "ellipsis",
          whiteSpace: "nowrap",
        }}
      >
        {trackerHost(tracker.url)}
      </span>
      <span style={{ color: tracker.ok ? "var(--color-text-primary)" : "var(--color-text-muted)", flexShrink: 0, fontVariantNumeric: "tabular-nums" }}>
        {tracker.ok
          ? `${tracker.seeders.toLocaleString()} seeders · ${tracker.leechers.toLocaleString()} downloading`
          : (tracker.error ?? "failed")}
      </span>
    </div>
  );
}

// trackerHost shortens "udp://tracker.example.org:1337/announce" to
// "tracker.example.org:1337 (udp)" so the row fits; the full URL is in
// the tooltip.
export function trackerHost(url: string): string {
  const m = /^([a-z0-9]+):\/\/([^/]+)/i.exec(url);
  return m ? `${m[2]} (${m[1].toLowerCase()})` : url;
}

const mutedText: React.CSSProperties = {
  margin: 0,
  fontSize: 12,
  color: "var(--color-text-muted)",
  lineHeight: 1.5,
};

const recheckBtn: React.CSSProperties = {
  display: "inline-flex",
  alignItems: "center",
  gap: 5,
  padding: "5px 10px",
  borderRadius: 6,
  border: "1px solid var(--color-border-default)",
  background: "transparent",
  color: "var(--color-text-secondary)",
  fontSize: 12,
  cursor: "pointer",
  flexShrink: 0,
};
