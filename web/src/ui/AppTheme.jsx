import { useLayoutEffect, useSyncExternalStore } from "react";
import { GraphicalProvider, theme } from "components/graphical";
import { currentMode, resolveMode, subscribeResolvedMode } from "../colorMode.js";

function getResolvedMode() {
  return resolveMode(currentMode());
}

function getServerSnapshot() {
  return "light";
}

// Resolves <html data-theme> ("light", "dark" or "auto") live to "light" or
// "dark", drives GraphicalProvider with that resolved mode, and mirrors it onto
// <html data-color-mode> so :root light-dark() tokens and .graphical-theme
// always flip in the same frame when the OS switches light/dark in auto mode.
export default function AppTheme({ children }) {
  const colorMode = useSyncExternalStore(subscribeResolvedMode, getResolvedMode, getServerSnapshot);

  useLayoutEffect(() => {
    document.documentElement.dataset.colorMode = colorMode;
  }, [colorMode]);

  useLayoutEffect(() => {
    return () => {
      delete document.documentElement.dataset.colorMode;
    };
  }, []);

  return (
    <GraphicalProvider document={theme} colorMode={colorMode}>
      {children}
    </GraphicalProvider>
  );
}
