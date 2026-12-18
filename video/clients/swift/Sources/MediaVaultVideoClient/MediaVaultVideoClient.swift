import Foundation
import OpenAPIURLSession

extension Client {
    /// A client for the MediaVault API at `serverURL`, which includes the API
    /// prefix (for example `https://media.example.com/api/v1`).
    public static func mediaVaultVideo(serverURL: URL) -> Client {
        Client(serverURL: serverURL, transport: URLSessionTransport())
    }
}
