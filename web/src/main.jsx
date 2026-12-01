import { StrictMode } from "react";
import { createRoot } from "react-dom/client";
import "components/graphical/styles.css";
import App from "./App.jsx";
import { getMode } from "./colorMode.js";
import AppTheme from "./ui/AppTheme.jsx";
import "./theme.css";

// Apply the stored mode before the first render, so the page and the theme
// scope start in the same mode.
document.documentElement.dataset.theme = getMode();

createRoot(document.getElementById("root")).render(
  <StrictMode>
    <AppTheme>
      <App />
    </AppTheme>
  </StrictMode>,
);
