// Host-side adapter between the Kotlin `IosGoogleSignInClient` and the GoogleSignIn-iOS SDK.
// Copy into the iOS app target. It only calls GIDSignIn; nonce and token handling live in Kotlin.
import GoogleSignIn
import UIKit
import LoginGoogleDomain // replace with the name of the Kotlin framework your app links

final class GoogleSignInSdkAdapter: NSObject, GoogleSignInSdk {
    private let presenter: () -> UIViewController

    /// `presenter` returns the view controller that presents the Google sheet.
    init(presenter: @escaping () -> UIViewController) {
        self.presenter = presenter
    }

    func signIn(nonce: String?, completion: @escaping (String?, Error?) -> Void) {
        DispatchQueue.main.async {
            // The nonce goes to the SDK exactly as given (raw, not hashed).
            GIDSignIn.sharedInstance.signIn(
                withPresenting: self.presenter(),
                hint: nil,
                additionalScopes: nil,
                nonce: nonce
            ) { result, error in
                completion(result?.user.idToken?.tokenString, error)
            }
        }
    }
}
