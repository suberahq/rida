import { useEffect, useState } from "react";
import { api } from "./api";

const message = (err: unknown) => (err instanceof Error ? err.message : String(err));

const count = (n: number, one: string, many: string) => `${n} ${n === 1 ? one : many}`;

/**
 * UnassignedNotice offers saved queries and boards from before each
 * connection had its own folder, tied to none, to the open connection.
 * It shows nothing when there are none.
 */
export function UnassignedNotice({
  connection,
  onMoved,
  onToast,
}: {
  /** The open connection, as shown: its name comes before " · ". */
  connection: string;
  onMoved: () => void;
  onToast: (msg: string) => void;
}) {
  const [u, setU] = useState<{ queries: number; boards: number; dir: string } | null>(null);
  const [moving, setMoving] = useState(false);
  const name = connection.split(" · ")[0];

  useEffect(() => {
    let live = true;
    api.savedQueries
      .unassigned()
      .then((x) => live && setU(x))
      .catch(() => {});
    return () => {
      live = false;
    };
  }, []);

  if (!u || u.queries + u.boards === 0) return null;
  const what = [
    u.queries > 0 && count(u.queries, "saved query", "saved queries"),
    u.boards > 0 && count(u.boards, "board", "boards"),
  ]
    .filter(Boolean)
    .join(" and ");

  async function adopt() {
    setMoving(true);
    try {
      const done = await api.savedQueries.adopt();
      setU({ ...u!, queries: 0, boards: 0 });
      onToast(`Moved ${done.queries + done.boards === 0 ? "nothing" : what} to ${name}`);
      onMoved();
    } catch (err) {
      onToast(`Not moved: ${message(err)}`);
    } finally {
      setMoving(false);
    }
  }

  return (
    <div className="unassigned-note" role="status">
      <span>
        {what} from before each connection had its own folder {u.queries + u.boards === 1 ? "is" : "are"} not tied to a
        connection. They wait in <span className="m">{u.dir}</span>.
      </span>
      <button className="btn" onClick={adopt} disabled={moving || !name}>
        {moving ? "Moving…" : `Move to ${name}`}
      </button>
    </div>
  );
}
