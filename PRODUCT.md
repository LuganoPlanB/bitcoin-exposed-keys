# Product

<!-- impeccable:product-schema 1 -->

## Platform

web

## Stack

VitePress with the Lugano Plan B Vite theme, published via GitHub Actions.

## Users

Bitcoin node operators and technical researchers who want to inspect public-key evidence in confirmed transactions and relate it to the UTXO set at a known block.

## Product Purpose

Help readers install the CLI, scan from an archival Bitcoin node, and interpret the local SQLite database. Document which observations the scanner recognizes and where script-level balances can be overcounted when grouped by key.

## Capabilities and Constraints

The CLI scans the active chain from genesis. It records public-key observations, supported script reuse and confirmed UTXOs. The published executable targets Linux x86_64. Readers supply their own archival Bitcoin Roots or Bitcoin Core node and local storage.

## Brand Commitments

Use the Plan B theme in a frugal, technical presentation.

## Evidence on Hand

The CLI, `README.md`, `schema.sql`, man page and Linux release workflow define the supported commands and data model.
