import { describe, it, expect, vi, beforeEach, afterEach } from "vitest";
import { PieceBarEngine, type BarColors } from "./pieceBarEngine";

// The engine redraws only while something on the bar is moving. These
// tests drive it frame by frame against a stand-in canvas and watch
// whether it asks for another frame.

const colors: BarColors = {
  downloading: "#3b9eff",
  success: "#34d399",
  warning: "#fbbf24",
  well: "#2a2a35",
  divider: "#3a3a4a",
};

// A 2D context that accepts every call and remembers what was assigned.
function fakeCanvas(): HTMLCanvasElement {
  const gradient = { addColorStop: () => {} };
  const ctx = new Proxy<Record<string | symbol, unknown>>({}, {
    get: (target, prop) => (prop in target ? target[prop] : () => gradient),
    set: (target, prop, value) => {
      target[prop] = value;
      return true;
    },
  });
  return { getContext: () => ctx, style: {}, width: 0, height: 0 } as unknown as HTMLCanvasElement;
}

describe("PieceBarEngine", () => {
  let frames: FrameRequestCallback[];
  let now: number;

  // runFrame draws the frame the engine asked for, 16ms on, and reports
  // whether it asked for another.
  function runFrame(): boolean {
    const due = frames;
    frames = [];
    now += 16;
    for (const f of due) f(now);
    return frames.length > 0;
  }

  // One piece of ten half downloaded, the rest missing.
  function engineWithPartialPiece(): PieceBarEngine {
    const engine = new PieceBarEngine(fakeCanvas(), colors);
    engine.resize(800, true);
    engine.applySnapshot(
      [{ length: 1, state: "partial" }, { length: 9, state: "missing" }],
      10,
      now,
    );
    return engine;
  }

  beforeEach(() => {
    frames = [];
    now = 1000;
    vi.stubGlobal("requestAnimationFrame", (cb: FrameRequestCallback) => frames.push(cb));
    vi.stubGlobal("cancelAnimationFrame", () => {});
  });

  afterEach(() => {
    vi.unstubAllGlobals();
  });

  it("keeps animating in-progress pieces while the torrent downloads", () => {
    engineWithPartialPiece();
    expect(runFrame()).toBe(true);
    expect(runFrame()).toBe(true);
  });

  it("holds in-progress pieces still once the torrent is paused", () => {
    const engine = engineWithPartialPiece();
    expect(runFrame()).toBe(true);

    engine.setActive(false);
    runFrame(); // redraws the bar in its still form
    expect(runFrame()).toBe(false);
  });

  it("starts moving again when the torrent resumes", () => {
    const engine = engineWithPartialPiece();
    engine.setActive(false);
    runFrame();
    expect(runFrame()).toBe(false);

    engine.setActive(true);
    expect(runFrame()).toBe(true);
  });
});
