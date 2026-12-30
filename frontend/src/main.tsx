import { StrictMode } from "react";
import { createRoot } from "react-dom/client";
import { MotionConfig } from "motion/react";
import "./index.css";
import App from "./App.tsx";
import { Toaster } from "@/components/ui/sonner";
import { initHome } from "@/lib/home";
// The backend must point at the right library before anything calls it.
void initHome().then(() => createRoot(document.getElementById("root")!).render(<StrictMode>
    <MotionConfig reducedMotion="user">
      <App />
      <Toaster position="bottom-left" offset={{ left: "calc(var(--sidebar-w) + 1rem)" }} duration={1000}/>
    </MotionConfig>
  </StrictMode>));
