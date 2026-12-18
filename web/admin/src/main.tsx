import { createRoot } from 'react-dom/client'
import './i18n'
import { initTheme } from './lib/theme'
import { App } from './App'
import './tokens.css'
import './styles.css'

initTheme()

const root = document.getElementById('root')
if (root) {
  createRoot(root).render(<App />)
}
