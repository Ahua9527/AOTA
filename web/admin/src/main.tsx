import { createRoot } from 'react-dom/client'
import { initI18n } from './i18n'
import { initTheme } from './lib/theme'
import { App } from './App'
import './tokens.css'
import './styles.css'

initTheme()

const root = document.getElementById('root')
if (root) {
  void initI18n().then(() => {
    createRoot(root).render(<App />)
  })
}
