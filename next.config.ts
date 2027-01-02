import type { NextConfig } from "next"

const isDev = process.env.NODE_ENV === "development"
const goPort = process.env.NEXT_PUBLIC_GO_PORT || "8080"

// Additional dev origins for cross-origin dev access (browser → LAN IP /
// SSH-tunnelled hostname). Comma-separated env var; leave empty for the
// default Next.js behaviour (`localhost` only).
const extraDevOrigins = (process.env.CREWSHIP_DEV_ORIGINS ?? "")
  .split(",")
  .map((s) => s.trim())
  .filter(Boolean)

const nextConfig: NextConfig = {
  ...(isDev ? {} : { output: "export" }),
  allowedDevOrigins: extraDevOrigins,
  images: {
    unoptimized: true,
  },
  experimental: {
    // Rewrite barrel imports of these packages to direct per-module
    // imports so tree-shaking sees through them. lucide-react alone is
    // imported in hundreds of files; recharts sits in the dashboard
    // landing route; date-fns shows up across list views.
    optimizePackageImports: ["lucide-react", "recharts", "date-fns"],
  },
  async rewrites() {
    if (!isDev) return []
    return [
      {
        source: "/api/:path*",
        destination: `http://localhost:${goPort}/api/:path*`,
      },
      // Same-host workbook editor (zero-config default): the backend owns
      // this prefix and sets its sandboxed policy.
      {
        source: "/_editor/:path*",
        destination: `http://localhost:${goPort}/_editor/:path*`,
      },
    ]
  },
}

export default nextConfig
