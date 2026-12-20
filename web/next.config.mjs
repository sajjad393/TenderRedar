/** @type {import('next').NextConfig} */
const nextConfig = {
  // Standalone output keeps the runtime image small (only the server + traced
  // deps). Vercel builds its own output and does not want a standalone bundle,
  // so it is skipped there — `process.env.VERCEL` is set by the platform.
  ...(process.env.VERCEL ? {} : { output: 'standalone' }),
  reactStrictMode: true,
  poweredByHeader: false,
  // Metadata for a tender is generated from the tender, so it resolves while the
  // page is already streaming — and Next then flushes <title>/<meta description>
  // at the *end* of the body. A browser hoists them into <head> and nobody
  // notices; Lighthouse, and any crawler or link unfurler that reads the raw
  // response, sees a page with no description at all. Lighthouse scored the
  // tender page 91 for SEO on exactly this. Blocking metadata streaming costs a
  // few milliseconds of TTFB and puts the tags where readers of the HTML expect
  // them. (Top-level key: `experimental.htmlLimitedBots` was rejected with
  // "Unrecognized key" on Next 15.5.4.)
  htmlLimitedBots: /.*/,
  async headers() {
    return [
      {
        source: '/:path*',
        headers: [
          { key: 'X-Content-Type-Options', value: 'nosniff' },
          { key: 'X-Frame-Options', value: 'DENY' },
          { key: 'Referrer-Policy', value: 'strict-origin-when-cross-origin' },
        ],
      },
    ]
  },
}

export default nextConfig
