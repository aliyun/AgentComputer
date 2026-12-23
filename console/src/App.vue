<script setup lang="ts">
import { NConfigProvider, NMessageProvider } from 'naive-ui'
import type { GlobalThemeOverrides } from 'naive-ui'
import { enUS, zhCN, dateEnUS, dateZhCN } from 'naive-ui'
import { computed } from 'vue'
import { useI18n } from 'vue-i18n'

const styles = getComputedStyle(document.documentElement)
const token = (name: string) => styles.getPropertyValue(`--${name}`).trim()
const accent = token('accent')
const accentHover = token('accent-hover')
const controlBorder = `1px solid ${token('rule-strong')}`
const activeBorder = `1px solid ${accent}`
const focusRing = `0 0 0 2px ${token('accent-ring')}`

const themeOverrides: GlobalThemeOverrides = {
  common: {
    primaryColor: accent,
    primaryColorHover: accentHover,
    primaryColorPressed: accentHover,
    primaryColorSuppl: accent,
    borderRadius: token('radius'),
    borderRadiusSmall: token('radius'),
    borderColor: token('rule'),
    bodyColor: token('surface'),
    cardColor: token('surface-raised'),
    modalColor: token('surface-raised'),
    popoverColor: token('surface-raised'),
    inputColor: token('surface-raised'),
    tableColor: token('surface-raised'),
    actionColor: token('surface-sunk'),
    hoverColor: token('surface-sunk'),
    dividerColor: token('rule'),
    textColorBase: token('ink'),
    textColor1: token('ink'),
    textColor2: token('ink-muted'),
    textColor3: token('ink-faint'),
    placeholderColor: token('ink-faint'),
    textColorDisabled: token('ink-faint'),
    successColor: token('ok'),
    warningColor: token('warn'),
    errorColor: token('danger'),
    infoColor: accent,
    fontFamily: token('font-sans'),
    fontFamilyMono: token('font-mono'),
    fontSize: token('font-size'),
    fontSizeSmall: token('font-size'),
    fontSizeMedium: token('font-size'),
    heightMedium: token('control-height'),
    heightSmall: token('control-height-sm'),
  },
  Button: {
    border: controlBorder,
    textColorPrimary: token('on-accent'),
    textColorHoverPrimary: token('on-accent'),
    textColorPressedPrimary: token('on-accent'),
    textColorFocusPrimary: token('on-accent'),
  },
  Input: {
    textColor: token('ink'),
    border: controlBorder,
    borderHover: activeBorder,
    borderFocus: activeBorder,
    boxShadowFocus: focusRing,
    color: token('surface-raised'),
    colorDisabled: token('surface-inset'),
  },
  Select: {
    peers: {
      InternalSelection: {
        border: controlBorder,
        borderHover: activeBorder,
        borderActive: activeBorder,
        borderFocus: activeBorder,
        boxShadowActive: focusRing,
        boxShadowFocus: focusRing,
        color: token('surface-raised'),
        colorDisabled: token('surface-inset'),
      },
    },
  },
  Switch: {
    railColor: token('rule-strong'),
    railColorActive: accent,
  },
  Card: {
    borderRadius: token('radius-lg'),
    titleFontSizeMedium: token('font-size'),
    titleFontSizeLarge: token('font-size'),
  },
}

const { locale } = useI18n()
const naiveLocale = computed(() => (locale.value === 'zh' ? zhCN : enUS))
const naiveDateLocale = computed(() => (locale.value === 'zh' ? dateZhCN : dateEnUS))
</script>

<template>
  <NConfigProvider
    :theme-overrides="themeOverrides"
    :locale="naiveLocale"
    :date-locale="naiveDateLocale"
  >
    <NMessageProvider :max="3" placement="bottom-right">
      <RouterView />
    </NMessageProvider>
  </NConfigProvider>
</template>
