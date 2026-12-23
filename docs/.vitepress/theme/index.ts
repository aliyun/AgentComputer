import { h } from 'vue'
import DefaultTheme from 'vitepress/theme'
import ArchDiagram from './components/ArchDiagram.vue'
import HomeCards from './components/HomeCards.vue'
import SkillDownload from './components/SkillDownload.vue'
import './custom.css'

export default {
  extends: DefaultTheme,
  Layout: () => h(DefaultTheme.Layout, null, {
    'home-features-after': () => h(HomeCards),
  }),
  enhanceApp({ app }) {
    app.component('ArchDiagram', ArchDiagram)
    app.component('SkillDownload', SkillDownload)
  },
}
