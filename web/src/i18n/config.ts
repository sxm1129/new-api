/*
Copyright (C) 2023-2026 QuantumNous

This program is free software: you can redistribute it and/or modify
it under the terms of the GNU Affero General Public License as
published by the Free Software Foundation, either version 3 of the
License, or (at your option) any later version.

This program is distributed in the hope that it will be useful,
but WITHOUT ANY WARRANTY; without even the implied warranty of
MERCHANTABILITY or FITNESS FOR A PARTICULAR PURPOSE. See the
GNU Affero General Public License for more details.

You should have received a copy of the GNU Affero General Public License
along with this program. If not, see <https://www.gnu.org/licenses/>.

For commercial licensing, please contact support@quantumnous.com
*/
import i18n, { type BackendModule } from 'i18next'
import LanguageDetector from 'i18next-browser-languagedetector'
import { initReactI18next } from 'react-i18next'

import {
  convertDetectedLanguage,
  normalizeInterfaceLanguage,
} from './languages'

export type LocaleResource = { translation: Record<string, string> }
type LocaleModule = { default: LocaleResource }

export const SUPPORTED_LANGUAGES = [
  'en',
  'zhCN',
  'fr',
  'ru',
  'ja',
  'vi',
  'zhTW',
] as const

export type SupportedLanguage = (typeof SUPPORTED_LANGUAGES)[number]

const LOCALE_LOADERS: Record<
  SupportedLanguage,
  () => Promise<[LocaleModule, LocaleModule]>
> = {
  en: () =>
    Promise.all([import('./locales/en.json'), import('./overlays/en.json')]),
  zhCN: () =>
    Promise.all([import('./locales/zh.json'), import('./overlays/zh.json')]),
  fr: () =>
    Promise.all([import('./locales/fr.json'), import('./overlays/fr.json')]),
  ru: () =>
    Promise.all([import('./locales/ru.json'), import('./overlays/ru.json')]),
  ja: () =>
    Promise.all([import('./locales/ja.json'), import('./overlays/ja.json')]),
  vi: () =>
    Promise.all([import('./locales/vi.json'), import('./overlays/vi.json')]),
  zhTW: () =>
    Promise.all([
      import('./locales/zh-TW.json'),
      import('./overlays/zh-TW.json'),
    ]),
}

function mergeLocale(
  base: LocaleResource,
  overlay: LocaleResource
): LocaleResource {
  return {
    translation: {
      ...base.translation,
      ...overlay.translation,
    },
  }
}

export async function loadLocaleResource(
  language: string
): Promise<LocaleResource> {
  const normalized = normalizeInterfaceLanguage(language) as SupportedLanguage
  const [base, overlay] = await LOCALE_LOADERS[normalized]()
  return mergeLocale(base.default, overlay.default)
}

export function createLazyLocaleBackend(
  loader: (language: string) => Promise<LocaleResource> = loadLocaleResource
): BackendModule {
  return {
    type: 'backend',
    init() {},
    read(language, _namespace, callback) {
      void (async () => {
        try {
          const resource = await loader(language)
          callback(null, resource.translation)
        } catch (error: unknown) {
          // Pass `true` as retryable data so i18next resets state to 0 instead
          // of permanently poisoning this language with state = -1 on transient
          // network blips (`maxRetries: 0` avoids startup retry backoff hangs).
          callback(error as Error, true)
        }
      })()
    },
  }
}

let initPromise: Promise<unknown> | null = null

export function initI18n(): Promise<unknown> {
  if (!initPromise) {
    initPromise = i18n
      .use(createLazyLocaleBackend())
      .use(LanguageDetector)
      .use(initReactI18next)
      .init({
        fallbackLng: 'en',
        supportedLngs: [...SUPPORTED_LANGUAGES],
        load: 'currentOnly',
        maxRetries: 0,
        nsSeparator: false, // Allow literal colons in keys (e.g., URLs, labels)
        debug: import.meta.env.DEV,
        interpolation: {
          escapeValue: false, // not needed for react as it escapes by default
        },
        react: {
          // Keep current UI mounted while switching locale chunks asynchronously.
          useSuspense: false,
        },
        detection: {
          order: ['localStorage', 'navigator'],
          caches: ['localStorage'],
          // Browsers report `zh-CN`/`zh-TW`/`zh`; map them onto our `zhCN`/`zhTW`
          // codes (non-Chinese codes pass through for normal supportedLngs matching).
          convertDetectedLanguage,
        },
      })
  }
  return initPromise
}

export default i18n
