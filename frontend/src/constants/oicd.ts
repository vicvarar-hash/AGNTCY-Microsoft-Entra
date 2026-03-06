/**
 * Copyright 2025 AGNTCY Contributors (https://github.com/agntcy)
 * SPDX-License-Identifier: Apache-2.0
 */

import { WebStorageStateStore } from 'oidc-client-ts';
import { AuthProviderProps } from 'react-oidc-context';
import config from '@/config';

export const defaultAuthConfigOptionsOIDC: Partial<AuthProviderProps> = {
  scope: config.OIDC_SCOPE || 'profile openid email offline_access',
  redirect_uri: `${window.location.protocol}//${window.location.host}`,
  post_logout_redirect_uri: `${window.location.protocol}//${window.location.host}`,
  automaticSilentRenew: true,
  response_type: 'code',
  loadUserInfo: false,
  userStore: new WebStorageStateStore({ store: localStorage }),
  stateStore: new WebStorageStateStore({ store: localStorage }),
  // extraQueryParams removed since Entra ID uses scopes for audience targeting
};

export const onSigninCallback = () => {
  window.history.replaceState({}, document.title, window.location.pathname);
};
