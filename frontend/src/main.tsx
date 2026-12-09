import { StrictMode } from "react";
import { createRoot } from "react-dom/client";
import App from "./App";
import { loadEngines } from "./api";
import { setupPlatform } from "./platform";
import "./styles.css";

setupPlatform();

// The engines describe themselves before anything is drawn that names one.
void loadEngines()
  .catch(() => [])
  .finally(() =>
    createRoot(document.getElementById("root") as HTMLElement).render(
      <StrictMode>
        <App />
      </StrictMode>,
    ),
  );
