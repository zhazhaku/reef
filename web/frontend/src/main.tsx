import { QueryClient, QueryClientProvider } from "@tanstack/react-query"
import { RouterProvider, createRouter } from "@tanstack/react-router"
import { StrictMode } from "react"
import ReactDOM from "react-dom/client"

import { AppProviders } from "./app-providers"
import "./i18n"
import "./index.css"
import { routeTree } from "./routeTree.gen"

const queryClient = new QueryClient()

// TanStack Router matches against location.pathname, which under /ui/dist/
// is "/ui/dist/reef/board", not "/reef/board". Without a matching basepath
// every route falls through to the not-found component.
// import.meta.env.BASE_URL is the vite `base` ("/ui/dist/" in build, "/" in dev).
const basepath = import.meta.env.BASE_URL.replace(/\/$/, "") || "/"

const router = createRouter({
  routeTree,
  basepath,
  context: {
    queryClient,
  },
})

declare module "@tanstack/react-router" {
  interface Register {
    router: typeof router
  }
}

const rootElement = document.getElementById("root")!
if (!rootElement.innerHTML) {
  const root = ReactDOM.createRoot(rootElement)
  root.render(
    <StrictMode>
      <AppProviders>
        <QueryClientProvider client={queryClient}>
          <RouterProvider router={router} />
        </QueryClientProvider>
      </AppProviders>
    </StrictMode>,
  )
}
