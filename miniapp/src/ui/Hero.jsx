// Герой -- карточка с подсветкой сверху. Холодный вариант включается, когда
// VPN-туннеля нет: цвет подсветки здесь несёт то же, что и метка состояния.
export function Hero({ cold = false, className = '', children }) {
  const cls = `hero${cold ? ' hero-cold' : ''}${className ? ` ${className}` : ''}`
  return <div class={cls}>{children}</div>
}
