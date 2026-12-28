// SPDX-License-Identifier: MIT
pragma solidity ^0.8.20;

// ReentrancyVault is a deliberately vulnerable ETH vault fixture used to
// verify uta's smart-contract audit mode and static-analysis tool adapters
// (Slither and Aderyn).
//
// Intentional vulnerabilities:
//   1. `withdrawAll` performs an external ETH call (`msg.sender.call`) before
//      zeroing `balances[msg.sender]`, enabling classic recursive reentrancy.
//   2. `sweep` lacks access control and lacks a zero-address check on `to`,
//      allowing any caller to drain or burn the vault's balance.
//
// DO NOT DEPLOY. Test fixture only.
contract ReentrancyVault {
    address public owner;
    mapping(address => uint256) public balances;

    constructor() {
        owner = msg.sender;
    }

    function deposit() external payable {
        require(msg.value > 0, "zero deposit");
        balances[msg.sender] += msg.value;
    }

    // Vulnerability 1: external interaction precedes state update (CEI violation).
    function withdrawAll() external {
        uint256 bal = balances[msg.sender];
        require(bal > 0, "insufficient balance");
        (bool ok, ) = msg.sender.call{value: bal}("");
        require(ok, "transfer failed");
        balances[msg.sender] = 0;
    }

    // Vulnerability 2: missing onlyOwner check + missing zero-address check.
    function sweep(address payable to) external {
        (bool ok, ) = to.call{value: address(this).balance}("");
        require(ok, "sweep failed");
    }
}
