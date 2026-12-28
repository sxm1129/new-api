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
import { createInstance } from 'i18next'
import { describe, expect, test } from 'vitest'

import {
  createLazyLocaleBackend,
  loadLocaleResource,
  SUPPORTED_LANGUAGES,
} from './config'
import {
  convertDetectedLanguage,
  normalizeInterfaceLanguage,
} from './languages'
import enOverlay from './overlays/en.json'
import frOverlay from './overlays/fr.json'
import jaOverlay from './overlays/ja.json'
import ruOverlay from './overlays/ru.json'
import viOverlay from './overlays/vi.json'
import zhTWOverlay from './overlays/zh-TW.json'
import zhOverlay from './overlays/zh.json'

describe('convertDetectedLanguage', () => {
  test('maps browser BCP-47 Chinese tags onto interface codes', () => {
    expect(convertDetectedLanguage('zh-TW')).toBe('zhTW')
    expect(convertDetectedLanguage('zh-HK')).toBe('zhTW')
    expect(convertDetectedLanguage('zh-MO')).toBe('zhTW')
    expect(convertDetectedLanguage('zh-Hant-TW')).toBe('zhTW')
    expect(convertDetectedLanguage('zh')).toBe('zhCN')
    expect(convertDetectedLanguage('zh-CN')).toBe('zhCN')
    expect(convertDetectedLanguage('zh-Hans')).toBe('zhCN')
  })

  test('keeps already-normalized interface codes stable (localStorage round-trip)', () => {
    // i18next caches `zhTW`/`zhCN` (the supportedLngs codes) to localStorage,
    // and the detector runs this converter on the cached value at every page
    // load — if `zhTW` does not survive the round-trip, a user who picked
    // Traditional Chinese is flipped to Simplified on the next load and the
    // cache is overwritten, making the flip permanent.
    expect(convertDetectedLanguage('zhTW')).toBe('zhTW')
    expect(convertDetectedLanguage('zhCN')).toBe('zhCN')
  })

  test('passes non-Chinese values through unchanged', () => {
    expect(convertDetectedLanguage('en')).toBe('en')
    expect(convertDetectedLanguage('fr-FR')).toBe('fr-FR')
    expect(convertDetectedLanguage('ja')).toBe('ja')
  })
})

describe('normalizeInterfaceLanguage', () => {
  test('normalizes Chinese variants case-insensitively and preserves all 7 locales', () => {
    expect(normalizeInterfaceLanguage('zh')).toBe('zhCN')
    expect(normalizeInterfaceLanguage('zh-cn')).toBe('zhCN')
    expect(normalizeInterfaceLanguage('zh_CN')).toBe('zhCN')
    expect(normalizeInterfaceLanguage('zh-Hans')).toBe('zhCN')
    expect(normalizeInterfaceLanguage('zhCN')).toBe('zhCN')
    expect(normalizeInterfaceLanguage('zh-tw')).toBe('zhTW')
    expect(normalizeInterfaceLanguage('zh_TW')).toBe('zhTW')
    expect(normalizeInterfaceLanguage('zh-HK')).toBe('zhTW')
    expect(normalizeInterfaceLanguage('zh-Hant-TW')).toBe('zhTW')
    expect(normalizeInterfaceLanguage('zhTW')).toBe('zhTW')
    expect(normalizeInterfaceLanguage('en')).toBe('en')
    expect(normalizeInterfaceLanguage('fr')).toBe('fr')
    expect(normalizeInterfaceLanguage('ja')).toBe('ja')
    expect(normalizeInterfaceLanguage('ru')).toBe('ru')
    expect(normalizeInterfaceLanguage('vi')).toBe('vi')
    expect(normalizeInterfaceLanguage('unknown-locale')).toBe('en')
    expect(normalizeInterfaceLanguage(null)).toBe('en')
  })
})

describe('i18n locale overlays', () => {
  test('merges refact_main overlay additions and overrides on top of upstream locales', async () => {
    const [en, zhCN] = await Promise.all([
      loadLocaleResource('en'),
      loadLocaleResource('zhCN'),
    ])
    expect(en.translation['Adaptive EWMA']).toBe('Adaptive EWMA')
    expect(en.translation['e.g. New API Console']).toBe('e.g. LFMaas Console')
    expect(zhCN.translation['Adaptive EWMA']).toBeTruthy()
  })

  test('preserves upstream New API attribution keys across all 7 locales', async () => {
    for (const lang of SUPPORTED_LANGUAGES) {
      const bundle = await loadLocaleResource(lang)
      expect(bundle.translation['NewAPI'], `${lang} NewAPI`).toBe('NewAPI')
      expect(bundle.translation['New API'], `${lang} New API`).not.toMatch(
        /hmaas|lfmaas/i
      )
      expect(
        bundle.translation['New API Project Repository:'],
        `${lang} repo label`
      ).not.toMatch(/hmaas|lfmaas/i)
    }
  })

  test('lazy backend loads initial locale and switches languages on demand', async () => {
    const instance = createInstance()
    await instance.use(createLazyLocaleBackend()).init({
      lng: 'en',
      fallbackLng: 'en',
      supportedLngs: [...SUPPORTED_LANGUAGES],
      load: 'currentOnly',
      nsSeparator: false,
      interpolation: { escapeValue: false },
    })

    expect(instance.t('e.g. New API Console')).toBe('e.g. LFMaas Console')

    await instance.changeLanguage('zhCN')
    expect(instance.t('Adaptive EWMA')).toBeTruthy()
    expect(instance.t('Adaptive EWMA')).not.toBe('Adaptive EWMA')
  })

  test('lazy backend recovers cleanly on retry after a transient chunk load failure', async () => {
    let failOnce = true
    const flakyLoader = async (language: string) => {
      if (language === 'ja' && failOnce) {
        failOnce = false
        throw new Error('simulated transient chunk failure')
      }
      return loadLocaleResource(language)
    }

    const instance = createInstance()
    await instance.use(createLazyLocaleBackend(flakyLoader)).init({
      lng: 'en',
      fallbackLng: 'en',
      supportedLngs: [...SUPPORTED_LANGUAGES],
      load: 'currentOnly',
      maxRetries: 0,
      nsSeparator: false,
      interpolation: { escapeValue: false },
    })

    // First attempt to switch to Japanese fails transiently and falls back to English.
    await instance.changeLanguage('ja')
    expect(instance.hasResourceBundle('ja', 'translation')).toBe(false)
    expect(instance.t('Cancel')).toBe('Cancel')

    // Subsequent attempt retries cleanly instead of being stuck in state = -1.
    await instance.changeLanguage('en')
    await instance.changeLanguage('ja')
    expect(instance.hasResourceBundle('ja', 'translation')).toBe(true)
    expect(instance.t('Cancel')).toBeTruthy()
    expect(instance.t('Cancel')).not.toBe('Cancel')
  })

  test('keeps identical key sets across all 7 overlay files with no upstream attribution overrides', () => {
    const overlays = {
      en: enOverlay.translation,
      fr: frOverlay.translation,
      ja: jaOverlay.translation,
      ru: ruOverlay.translation,
      vi: viOverlay.translation,
      'zh-TW': zhTWOverlay.translation,
      zh: zhOverlay.translation,
    }
    const expectedKeys = Object.keys(overlays.en).sort()

    for (const [locale, translation] of Object.entries(overlays)) {
      expect(Object.keys(translation).sort(), `${locale} overlay keys`).toEqual(
        expectedKeys
      )
      expect(translation).not.toHaveProperty('New API')
      expect(translation).not.toHaveProperty('NewAPI')
      expect(translation).not.toHaveProperty('New API Project Repository:')
    }
  })
})
