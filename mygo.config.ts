export default {
  name: "Aura Mail",
  slug: "aura-mail",
  identifier: "net.liuweifeng.auramail",
  version: "0.2.5",
  icon: "resources/icon.png",
  devUrl: "http://localhost:5173",
  devCommand: "pnpm run dev:web",
  buildCommand: "pnpm run build:web",
  frontendDist: "dist",
  bindings: "mygo.ts",
  out: "build",
  updates: {
    publicKey: "088XH7MGBarqKt0vk3kr2vAWDROc+GLl7IjiKEaRTK4=",
    github: "liuweifeng/aura-mail",
    tagPrefix: "v",
    changelog: "CHANGELOG.md",
    deltas: 3,
  },
  macos: {
    infoPlist: {
      CFBundleDevelopmentRegion: "zh-Hans",
      CFBundleLocalizations: ["zh-Hans", "zh-Hant", "en"],
      CFBundleAllowMixedLocalizations: true,
    },
  },
};
