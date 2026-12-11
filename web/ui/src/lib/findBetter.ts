// "Find a better release" for a download that has stalled or is too slow.
//
// Haul cannot search: it does not know the indexers or what the torrent
// was for. The app that asked for the torrent (Pilot or Prism) does, so
// Haul asks it, through POST /api/v1/torrents/{hash}/research. That app
// blocks this release, removes the torrent from Haul and downloads the
// best other release it finds.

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
 * True when another release can be asked for: an app requested the
 * torrent and it has not finished. It does not have to be stalled: a
 * download that is merely slow can be swapped for another release too.
 */
export function canFindBetter(t: Pick<TorrentInfo, "requester" | "status">): boolean {
  return requesterApp(t) !== null && t.status !== "completed" && t.status !== "seeding";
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
    // The app searches every indexer, which takes about half a minute.
    // One notice stays up for that time and then turns into the result.
    const notice = toast.loading(`${app} is searching for another release…`);
    research.mutate(t.info_hash, {
      onSuccess: (r) => {
        if (r.result === "grabbed") {
          toast.success(`${app} is downloading another release: ${r.release_title}`, { id: notice });
          onReplaced?.();
        } else {
          toast.error(r.reason || `${app} found no other release`, { id: notice });
        }
      },
      onError: (e) => toast.error((e as Error).message, { id: notice }),
    });
  }

  return { find, pending: research.isPending };
}
