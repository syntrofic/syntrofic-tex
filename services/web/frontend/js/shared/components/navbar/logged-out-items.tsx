import { useTranslation } from 'react-i18next'
import NavLinkItem from '@/shared/components/navbar/nav-link-item'
import { useSendProjectListMB } from '@/features/project-list/components/project-list-events'

export default function LoggedOutItems({
  showSignUpLink,
}: {
  showSignUpLink: boolean
}) {
  const { t, i18n } = useTranslation()
  let signInLabel = t('log_in')
  if (!showSignUpLink) {
    signInLabel = i18n.language?.startsWith('zh') ? '登录或注册' : 'Sign in or Sign up'
  }
  const sendMB = useSendProjectListMB()

  return (
    <>
      {showSignUpLink ? (
        <NavLinkItem
          href="/register"
          className="primary nav-account-item"
          onClick={() => {
            sendMB('menu-click', { item: 'register', location: 'top-menu' })
          }}
        >
          {t('sign_up')}
        </NavLinkItem>
      ) : null}
      <NavLinkItem
        href="/login"
        className="nav-account-item"
        onClick={() => {
          sendMB('menu-click', { item: 'login', location: 'top-menu' })
        }}
      >
        {signInLabel}
      </NavLinkItem>
    </>
  )
}
