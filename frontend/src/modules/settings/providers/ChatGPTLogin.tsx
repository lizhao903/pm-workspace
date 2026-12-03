// powered by dsh - https://github.com/deepseek-ai/deepseek-harness

import { useEffect, useRef, useState } from 'react'
import { errorText, providersApi, useChatGPTLoginStatus, useChatGPTProviderChange, type AgentProvider } from '../../../core/data'
import { Button } from '../../../core/ui'

export function ChatGPTLogin({ provider, name, disabled, onConnected }: {
  provider?: AgentProvider
  name: string
  disabled: boolean
  onConnected: (provider: AgentProvider) => void
}) {
  const [attempt, setAttempt] = useState<{ id: string; url: string }>()
  const [pending, setPending] = useState(false)
  const [error, setError] = useState('')
  const status = useChatGPTLoginStatus(attempt?.id ?? '')
  const changed = useChatGPTProviderChange()
  const handled = useRef('')

  useEffect(() => {
    const result = status.data
    if (!attempt || (result?.status !== 'connected' && result?.status !== 'needs_consent') || handled.current === attempt.id) return
    handled.current = attempt.id
    changed(result.provider)
    onConnected(result.provider)
  }, [attempt, status.data, changed, onConnected])

  async function start() {
    setError('')
    setAttempt(undefined)
    setPending(true)
    // Open on the click so the browser's popup blocker can associate it with the user's action.
    const browser = window.open('about:blank', '_blank')
    if (browser) browser.opener = null
    try {
      const result = await providersApi.chatGPTStart({ name, provider_id: provider?.id })
      setAttempt({ id: result.id, url: result.authorization_url })
      if (browser && !browser.closed) browser.location.replace(result.authorization_url)
    } catch (err) {
      browser?.close()
      setError(errorText(err))
    } finally {
      setPending(false)
    }
  }

  async function signOut() {
    if (!provider) return
    setError('')
    setPending(true)
    try {
      const { warning, ...updated } = await providersApi.chatGPTSignOut(provider.id)
      changed(updated)
      setError(warning || '')
    } catch (err) {
      setError(errorText(err))
    } finally {
      setPending(false)
    }
  }

  async function cancel() {
    if (!attempt) return
    setError('')
    try {
      await providersApi.chatGPTCancel(attempt.id)
      setAttempt(undefined)
    } catch (err) {
      setError(errorText(err))
    }
  }

  const result = status.data
  const waiting = attempt && (!result || result.status === 'pending')
  const retryURL = result?.status === 'pending' ? result.authorization_url : undefined
  const failure = error || (result?.status === 'failed' || result?.status === 'needs_consent' ? result.message : '')
  return (
    <div className="field">
      <div className="field-label">ChatGPT 账号</div>
      {provider?.oauth_account && <div>{provider.oauth_account}</div>}
      <div className="pv-muted">
        {provider?.oauth_connected ? '模型请求使用你的 ChatGPT 订阅额度。' : '登录后授权工作台使用你的 ChatGPT 订阅额度。'}
        {' '}<a href="https://chatgpt.com/settings/usage" target="_blank" rel="noopener noreferrer">查看用量</a>
      </div>
      <div className="pv-test-line">
        {!waiting && (
          <Button variant="outline" data-oai-siwc-button="" disabled={disabled || pending} onClick={() => void start()}>
            {pending ? '正在打开登录…' : provider?.oauth_connected ? '重新授权' : 'Continue with ChatGPT'}
          </Button>
        )}
        {provider?.oauth_connected && !waiting && (
          <Button disabled={disabled || pending} onClick={() => void signOut()}>断开连接</Button>
        )}
        {waiting && (
          <>
            <a href={retryURL ?? attempt.url} target="_blank" rel="noopener noreferrer">重新打开授权页</a>
            <Button size="sm" onClick={() => void cancel()}>取消登录</Button>
          </>
        )}
      </div>
      {waiting && <div className="pv-muted" role="status">请在 ChatGPT 授权页完成登录，然后返回工作台。</div>}
      {failure && <div className="danger-text" role="alert">{failure}</div>}
    </div>
  )
}
