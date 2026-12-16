const configureSidePanel = async () => {
  if (!chrome.sidePanel?.setPanelBehavior) return
  await chrome.sidePanel.setPanelBehavior({ openPanelOnActionClick: true })
}

chrome.runtime.onInstalled.addListener(() => void configureSidePanel())
chrome.runtime.onStartup.addListener(() => void configureSidePanel())
