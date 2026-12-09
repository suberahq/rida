let ctx: AudioContext | null = null;

/**
 * chime plays two soft notes, for a request that waits for approval. It
 * makes no sound where the window may not play audio.
 */
export function chime() {
  try {
    ctx ??= new AudioContext();
    if (ctx.state === "suspended") ctx.resume().catch(() => {});
    const start = ctx.currentTime;
    [659.25, 987.77].forEach((freq, i) => {
      const t = start + i * 0.14;
      const osc = ctx!.createOscillator();
      const gain = ctx!.createGain();
      osc.type = "sine";
      osc.frequency.value = freq;
      gain.gain.setValueAtTime(0, t);
      gain.gain.linearRampToValueAtTime(0.12, t + 0.02);
      gain.gain.exponentialRampToValueAtTime(0.001, t + 0.45);
      osc.connect(gain).connect(ctx!.destination);
      osc.start(t);
      osc.stop(t + 0.5);
    });
  } catch {
    // No audio here: the banner and the badge still tell.
  }
}
