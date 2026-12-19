package com.latenighthack.social.login.v2.domain

import com.latenighthack.ktbuf.net.RpcClient
import com.latenighthack.ktstore.KeyValueStore
import com.latenighthack.social.login.v2.LoginServiceRpc
import com.latenighthack.social.login.v2.platform.LoginPlatform
import com.latenighthack.social.runtime.DomainLifecycle
import com.latenighthack.social.runtime.SocialScope
import me.tatarka.inject.annotations.IntoSet
import me.tatarka.inject.annotations.Provides

/** The login.v2 server audience bound into every account authorization (for example "login.v2:slowpost.example"). */
class LoginV2Audience(val value: String)

/**
 * kotlin-inject bindings for login.v2. The app provides the [RpcClient] (shared with the other
 * features), the [KeyValueStore], its platform's [LoginPlatform] and the [LoginV2Audience].
 */
interface LoginV2Providers {
    @Provides
    @SocialScope
    fun loginV2ManagerImpl(
        rpcClient: RpcClient,
        platform: LoginPlatform,
        keyValueStore: KeyValueStore,
        audience: LoginV2Audience,
    ): LoginV2ManagerImpl = LoginV2ManagerImpl(LoginServiceRpc(rpcClient), platform, keyValueStore, audience.value)

    @Provides
    fun loginV2Manager(impl: LoginV2ManagerImpl): LoginV2Manager = impl

    @Provides
    @IntoSet
    fun loginV2Lifecycle(impl: LoginV2ManagerImpl): DomainLifecycle = impl
}
