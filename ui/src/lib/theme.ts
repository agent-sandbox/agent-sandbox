const KEY = 'as.theme'

export const THEMES = ['abyss', 'light', 'dark', 'synthwave', 'cupcake'] as const
export type Theme = (typeof THEMES)[number]

// Used until the user picks one.
export const DEFAULT_THEME: Theme = 'abyss'

// The sun/moon toggle switches between these two.
export const LIGHT_THEME: Theme = 'light'
export const DARK_THEME: Theme = 'dark'

export function getTheme(): Theme {
  const saved = localStorage.getItem(KEY)
  if (saved && (THEMES as readonly string[]).includes(saved)) return saved as Theme
  return DEFAULT_THEME
}

export function applyTheme(t: Theme): void {
  document.documentElement.setAttribute('data-theme', t)
  localStorage.setItem(KEY, t)
}
