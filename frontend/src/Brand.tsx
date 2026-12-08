import mark from "./rida-mark-small.svg";

/** The Rida mark and name, as shown in the app's headers. */
export function Brand() {
  return (
    <div className="brand">
      <img src={mark} alt="" width={20} height={20} />
      Rida
    </div>
  );
}
