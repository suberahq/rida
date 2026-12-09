import { useEffect, useState } from "react";
import { api, engines } from "./api";

/** The commands, as in the design. */
const COMMANDS: [string, string][] = [
  ["rida query", "Run SQL or a saved query that reads"],
  ["rida check", "Run the health checks"],
  ["rida apply", "Run a write or schema change under the policy"],
  ["rida diff", "Dry run a write and print the row diff"],
  ["rida audit", "Read what ran, and who ran it"],
  ["rida mcp", "Serve tools to an agent"],
];

const EXIT_CODES: [string, string][] = [
  ["0", "Done"],
  ["1", "The command could not run"],
  ["2", "Blocked by policy"],
  ["3", "Waiting for approval"],
  ["4", "A health check failed"],
];

type Tone = "prompt" | "dim" | "pass" | "warn" | "fail" | "before" | "after";
/** A line of the example: text, with parts colored as a terminal shows them. */
type Line = (string | [Tone, string])[];

const EXAMPLE: Line[] = [
  [["prompt", "$"], " rida query shop-staging --saved unpaid-orders --days 14"],
  [["dim", "   id   email                  total   created_at"]],
  ["48102   m.tamm@example.com    129.00   2026-11-21 09:14"],
  ["48077   k.saar@example.com     54.90   2026-11-20 17:02"],
  [["dim", "37 rows · 84 ms · read-only"]],
  [],
  [["prompt", "$"], " rida check shop-prod"],
  [["pass", "pass"], "  idle transactions, table bloat, vacuum, wraparound, sequence limits"],
  [["warn", "warn"], "  Unused indexes: 3 indexes were never used since statistics began (212 MB)."],
  [["fail", "fail"], "  Long-running queries: 1 query has run for 12 min (pid 8790)."],
  [["dim", "exit 4"]],
  [],
  [["prompt", "$"], " rida apply shop-prod -f migrations/004_orders_index.sql"],
  ["Checked against policy production-default"],
  [["pass", "pass"], "  lock taken: does not block reads or writes · estimated build time: about 40 s"],
  [["warn", "hold"], "  Schema changes here run from Review change, after you approve them."],
  ["Review opened in Rida's Approvals: request r4-8f2c."],
  [["dim", "exit 3"]],
  [],
  [["prompt", "$"], " rida diff shop-staging -f fix_status.sql"],
  ["Dry run, rolled back. 2 rows would change:"],
  ["  orders 48207  status  ", ["before", "pending"], " → ", ["after", "paid"]],
  ["  orders 48211  status  ", ["before", "pending"], " → ", ["after", "paid"]],
];

/** Settings › Command line: the commands, their exit codes, and how to install `rida`. */
export function CommandLineSettings({ onToast }: { onToast?: (text: string) => void }) {
  const [info, setInfo] = useState<{ command: string; install: string } | null>(null);
  const [copied, setCopied] = useState(false);
  const urlEngines = engines().filter((e) => (e.urlSchemes?.length ?? 0) > 0);
  useEffect(() => {
    api.settings.commandLine().then(setInfo, () => setInfo({ command: "rida", install: "" }));
  }, []);

  function copy() {
    if (!info?.install) return;
    navigator.clipboard.writeText(info.install).then(
      () => {
        setCopied(true);
        window.setTimeout(() => setCopied(false), 1500);
      },
      () => onToast?.("Could not copy"),
    );
  }

  return (
    <main className="settings-main cli-settings">
      <div className="cli-head">
        <h2>Command line</h2>
        <span className="muted">The same connections, policies and history as the app</span>
        <div className="spacer" />
        <button className="btn" disabled={!info?.install} onClick={copy}>
          {copied ? "Copied" : "Copy install command"}
        </button>
      </div>
      {info?.install && (
        <p className="cli-install muted">
          Run it in a terminal to put <span className="m">rida</span> on your PATH:{" "}
          <span className="m cli-install-command">{info.install}</span>
        </p>
      )}
      <div className="cli-body">
        <nav className="cli-ref" aria-label="Commands">
          <div className="g">Commands</div>
          <dl className="cli-list">
            {COMMANDS.map(([cmd, what]) => (
              <div key={cmd}>
                <dt className="m">{cmd}</dt>
                <dd className="muted">{what}</dd>
              </div>
            ))}
          </dl>
          <div className="g">Exit codes</div>
          <dl className="cli-list">
            {EXIT_CODES.map(([code, what]) => (
              <div key={code}>
                <dt className="m">{code}</dt>
                <dd className="muted">{what}</dd>
              </div>
            ))}
          </dl>
          <p className="muted cli-note">
            In CI there is no one to approve, so writes that need approval stop with code 3 and open a review in Rida's
            Approvals. At a terminal you approve them there, typing the connection's name on production.
          </p>
          <p className="muted cli-note">
            A connection is a saved connection's name, or a URL such as{" "}
            {urlEngines.map((e, i) => (
              <span key={e.driver}>
                {i > 0 && (i === urlEngines.length - 1 ? " or " : ", ")}
                <span className="m">{e.urlSchemes?.[0]}://</span>
              </span>
            ))}{" "}
            with <span className="m">--env</span>; passwords come from the keychain, or for a URL from the engine's own
            variable, such as{" "}
            {urlEngines
              .filter((e) => e.passwordEnv)
              .map((e, i) => (
                <span key={e.driver}>
                  {i > 0 && " or "}
                  <span className="m">{e.passwordEnv}</span>
                </span>
              ))}
            . <span className="m">rida help</span> lists every option.
          </p>
        </nav>
        <div className="cli-terminal m" role="img" aria-label="Examples of rida query, check, apply and diff">
          {EXAMPLE.map((line, i) => (
            <div key={i}>
              {line.length === 0
                ? " "
                : line.map((part, j) =>
                    typeof part === "string" ? (
                      <span key={j}>{part}</span>
                    ) : (
                      <span key={j} className={`cli-${part[0]}`}>
                        {part[1]}
                      </span>
                    ),
                  )}
            </div>
          ))}
        </div>
      </div>
    </main>
  );
}
