/** @type {import('next').NextConfig} */

// Ядро: входная дверь на Go (core), за ней — Python.
const APP_ORIGIN = process.env.APP_ORIGIN ?? 'http://core:8000'


const nextConfig = {
  reactStrictMode: true,
  experimental: {
    // Решает проблему со статикой
    largePageDataBytes: 128 * 100000, // 128KB
  },
  // Для production-сборки
  output: process.env.NODE_ENV === 'production' ? 'standalone' : undefined,
  
  // Добавьте для решения проблемы с путями
  assetPrefix: process.env.NODE_ENV === 'production' ? '/_next' : '',
  
  // Решает проблему с шрифтами
  // optimizeFonts: true,
  // fontLoaders: [
  //   { loader: '@next/font/google', options: { subsets: ['latin'] } }
  // ],
  
  // Настройки для Docker
  distDir: '.next',
  generateBuildId: async () => 'build-id',

  eslint: {
    ignoreDuringBuilds: true,
  },
  typescript: {
    ignoreBuildErrors: true,
  },
  images: {
    unoptimized: true,
  },
  async rewrites() {
    return [
      { source: '/api/:path*', destination: `${APP_ORIGIN}/api/:path*` },
      // Инструменты для ИИ: сервис go/cmd/mcp.
      { source: '/mcp', destination: 'http://mcp:8090/mcp' },
      // Сервис переговорки: go/cmd/table. На поддомене эта дорога не нужна, см. TABLE_PUBLIC_URL.
      { source: '/table/:path*', destination: 'http://table:8092/:path*' },
      // Помощник с домашней машины: забирает речь на распознавание. Остальные ручки transcript наружу не смотрят.
      { source: '/transcript/helper/:path*', destination: 'http://transcript:8094/helper/:path*' },
    ]
  },


  webpack: (config, { isServer }) => {
    if (isServer) {
      // Excalidraw — только клиент, исключаем из серверного бандла
      config.resolve.alias['@excalidraw/excalidraw'] = false;
    }
    return config;
  },
  // Если используешь transpilePackages:
  transpilePackages: ['@excalidraw/excalidraw'],
}

export default nextConfig
