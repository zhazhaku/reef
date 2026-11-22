import path from "path"

import tailwindcss from "@tailwindcss/vite"
import { tanstackRouter } from "@tanstack/router-plugin/vite"
import react from "@vitejs/plugin-react"
import { defineConfig } from "vite"

// https://vite.dev/config/
export default defineConfig(({ command }) => ({
  // The Go server embeds this bundle and serves it under /ui/dist/.
  // Without a matching `base`, Vite emits absolute /assets/... URLs which 404
  // behind that prefix and the page renders blank.
  // Dev keeps "/" so `pnpm dev` works on its own port.
  base: command === "build" ? "/ui/dist/" : "/",
  plugins: [
    tanstackRouter({
      target: "react",
      autoCodeSplitting: true,
    }),
    react(),
    tailwindcss(),
  ],
  resolve: {
    alias: {
      "@": path.resolve(__dirname, "./src"),
    },
  },
  build: {
    chunkSizeWarningLimit: 2048,
  },
  server: {
    proxy: {
      "/api": {
        target: "http://localhost:18800",
        changeOrigin: true,
      },
      "/pico/media": {
        target: "http://localhost:18800",
        changeOrigin: true,
      },
      "/pico/ws": {
        target: "ws://localhost:18800",
        ws: true,
      },
    },
  },
}))
