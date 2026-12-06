//! Outbound TLS provider selection for post-quantum key exchange.
//!
//! reqwest 0.12's default `rustls-tls` feature pins the ring provider, which
//! cannot offer X25519MLKEM768. This crate builds reqwest without a provider and
//! installs aws-lc-rs with `prefer-post-quantum` so hybrid ML-KEM is negotiated
//! when the peer supports it, with classical X25519 still available as fallback.

use std::sync::Once;

static INSTALL_PROVIDER: Once = Once::new();

/// Install the process-wide rustls CryptoProvider used by every reqwest Client.
/// Safe to call repeatedly; later calls are no-ops.
pub fn install_default_provider() {
    INSTALL_PROVIDER.call_once(|| {
        // Prefer post-quantum when available; ignore AlreadyInstalled from tests
        // or embedding hosts that installed a provider first.
        let _ = rustls::crypto::aws_lc_rs::default_provider().install_default();
    });
}

/// Build a default outbound HTTPS client after ensuring the PQ-capable provider is set.
pub fn client() -> reqwest::Client {
    install_default_provider();
    reqwest::Client::new()
}

/// Build an outbound HTTPS client that does not follow redirects.
pub fn https_client() -> Result<reqwest::Client, reqwest::Error> {
    install_default_provider();
    reqwest::Client::builder()
        .redirect(reqwest::redirect::Policy::none())
        .build()
}

#[cfg(test)]
mod tests {
    use super::*;
    use std::sync::Arc;

    #[test]
    fn outbound_tls_prefers_post_quantum_key_exchange() {
        install_default_provider();
        let provider = rustls::crypto::CryptoProvider::get_default()
            .cloned()
            .unwrap_or_else(|| Arc::new(rustls::crypto::aws_lc_rs::default_provider()));
        let first = provider.kx_groups.first().map(|group| group.name());
        assert_eq!(first, Some(rustls::NamedGroup::X25519MLKEM768));
        assert!(
            provider
                .kx_groups
                .iter()
                .any(|group| group.name() == rustls::NamedGroup::X25519),
            "classical X25519 must remain available as fallback"
        );
    }
}
