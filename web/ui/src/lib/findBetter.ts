// "Find a better release" for a torrent that has stalled.
//
// Haul cannot search: it does not know the indexers or what the torrent
// was for. The app that asked for the torrent (Pilot or Prism) does, so
// Haul asks it, through POST /api/v1/torrents/{hash}/research. That app
// blocks the stalled release, removes the torrent from Haul and
// downloads the best other release it finds.

import { toast } from "sonner";
import { useConfirm } from "@beacon-shared/ConfirmDialog";
import { useResearchTorrent, type TorrentInfo } from "@/api/torrents";

/** The app that asked for the torrent, or null when it was added by hand. */
export function requesterApp(t: Pick<TorrentInfo, "requester">): "Pilot" | "Prism" | null {
  if (t.requester === "pilot") return "Pilot";
  if (t.requester === "prism") return "Prism";
  return null;
}

/**
 * True while the torrent is stalled: either it is downloading and gets
 * nothing, or Haul gave up and paused it (stalled_at).
 */
export function isStalledNow(t: Pick<TorrentInfo, "status" | "stalled" | "stalled_at">): boolean {
  return !!t.stalled_at || (t.status === "downloading" && t.stalled);
}

/**
 * Returns find(t), which asks first and then has the requesting app look
 * for another release, and pending while that runs. onReplaced is called
 * when another release was found: the stalled torrent is gone by then.
 */
export function useFindBetter(onReplaced?: () => void) {
  const confirm = useConfirm();
  const research = useResearchTorrent();

  async function find(t: TorrentInfo) {
    const app = requesterApp(t);
    if (!app) return;
    const ok = await confirm({
      title: "Find a better release",
      message: `${app} will block this release so it is not picked again, remove "${t.name}" from Haul, and download the best other release it finds. What was downloaded so far stays on disk.`,
      confirmLabel: "Find a better release",
    });
    if (!ok) return;
    research.mutate(t.info_hash, {
      onSuccess: (r) => {
        if (r.result === "grabbed") {
          toast.success(`${app} is downloading another release: ${r.release_title}`);
          onReplaced?.();
        } else {
          toast.error(r.reason || `${app} found no other release`);
        }
      },
      onError: (e) => toast.error((e as Error).message),
    });
  }

  return { find, pending: research.isPending };
}
