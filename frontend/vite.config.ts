import tailwindcss from "@tailwindcss/vite";
import react from "@vitejs/plugin-react";
import { defineConfig } from "vitest/config";

export default defineConfig({
  plugins: [react(), tailwindcss()],
  build: {
    // The Go server embeds this directory.
    outDir: "../backend/internal/web/dist",
    emptyOutDir: true,
    // The content security policy does not allow data: URLs.
    assetsInlineLimit: 0,
  },
  server: { proxy: { "/v1": "http://localhost:8080" } },
  test: { environment: "jsdom" },
});
