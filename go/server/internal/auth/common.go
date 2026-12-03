package auth

import (
	_ "embed"
	"slices"
	"strings"
)

// common_passwords.txt is made from SecLists' list of the million most used
// passwords (MIT, common_passwords.LICENSE;
// https://github.com/danielmiessler/SecLists,
// Passwords/Common-Credentials/xato-net-10-million-passwords-1000000.txt):
// the first 10,000, and those of 10 or more characters in the first 300,000.
//
//go:embed common_passwords.txt
var commonPasswordsText string

var commonPasswords = strings.Fields(commonPasswordsText)

// CommonPasswordMessage is the answer to a new password that is on the list.
const CommonPasswordMessage = "This password is on a list of common passwords. Choose a different one."

// IsCommonPassword reports whether a new password is one that guessers try
// first, in any letter case. It is for choosing a password only: a login must
// keep accepting one that was chosen before.
func IsCommonPassword(password string) bool {
	return slices.Contains(commonPasswords, strings.ToLower(password))
}
