package com.latenighthack.social.login.v2.usecase

import com.latenighthack.social.account.domain.AccountManager
import com.latenighthack.social.login.v2.domain.LoginV2Manager
import com.latenighthack.social.runtime.DomainLifecycle
import me.tatarka.inject.annotations.Provides

/** kotlin-inject bindings for the login.v2 use cases. Requires LoginV2Providers and AccountProviders. */
interface LoginV2UseCaseProviders {
    @Provides
    fun signInUseCase(login: LoginV2Manager, account: AccountManager, lifecycles: Set<DomainLifecycle>): SignInUseCase =
        SignInUseCase(login, account, lifecycles)

    @Provides
    fun createLoginAccountUseCase(login: LoginV2Manager, account: AccountManager): CreateLoginAccountUseCase =
        CreateLoginAccountUseCase(login, account)

    @Provides
    fun createRecoveryCodeUseCase(login: LoginV2Manager): CreateRecoveryCodeUseCase = CreateRecoveryCodeUseCase(login)

    @Provides
    fun recoverWithCodeUseCase(login: LoginV2Manager, signIn: SignInUseCase): RecoverWithCodeUseCase = RecoverWithCodeUseCase(login, signIn)

    @Provides
    fun removeRecoveryCodeUseCase(login: LoginV2Manager): RemoveRecoveryCodeUseCase = RemoveRecoveryCodeUseCase(login)

    @Provides
    fun watchRecoveryCodeUseCase(login: LoginV2Manager): WatchRecoveryCodeUseCase = WatchRecoveryCodeUseCase(login)
}
