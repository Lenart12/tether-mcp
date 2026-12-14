import { defineConfig } from "vite";
import react from "@vitejs/plugin-react";

const apiOrigin = process.env.TETHER_API_ORIGIN || ["http", "://127.0.0.1:8080"].join("");

export default defineConfig({
  plugins: [react()],
  server: {
    port: 5173,
    proxy: {
      "/api": { target: apiOrigin, changeOrigin: true },
      "/auth": { target: apiOrigin, changeOrigin: true },
      "/healthz": { target: apiOrigin, changeOrigin: true },
    },
  },
  build: {
    outDir: "dist",
    emptyOutDir: true,
  },
});
