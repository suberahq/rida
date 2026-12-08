import { StrictMode } from "react";
import { createRoot } from "react-dom/client";
import App from "./App";
import { setupPlatform } from "./platform";
import "./styles.css";

setupPlatform();

createRoot(document.getElementById("root") as HTMLElement).render(
  <StrictMode>
    <App />
  </StrictMode>,
);
