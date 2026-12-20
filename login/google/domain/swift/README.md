# Google sign-in on iOS

`IosGoogleSignInClient` does not link the GoogleSignIn SDK (no CocoaPods/cinterop in this build).
The host app supplies a `GoogleSignInSdk`: copy `GoogleSignInSdkAdapter.swift` into the app target.

1. Add GoogleSignIn-iOS (Swift Package or CocoaPod) to the app; the `nonce:` overload of `signIn` needs a version that has it (7.1+ per the owner's note; confirm against the version you pin).
2. Info.plist, supplied by the host (nothing is in source here):
   - `GIDClientID`: the iOS OAuth client ID.
   - `GIDServerClientID`: the web client ID. The id token's `aud` must be this value, which the server lists as its Google audience.
   - A URL type whose scheme is the iOS client's reversed client ID.
3. In the app delegate / scene, forward URLs: `GIDSignIn.sharedInstance.handle(url)`.
4. Bind it: `IosGoogleSignInClient(sdk: GoogleSignInSdkAdapter(presenter: { topViewController }))` as the `GoogleSignInClient`.
5. Replace the `import LoginGoogleDomain` line with the Kotlin framework your app links.

A dismissed sheet surfaces as `GoogleSignInClient.UserCancelledException`.
