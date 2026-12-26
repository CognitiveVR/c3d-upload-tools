#!/usr/bin/env pwsh

<#
.SYNOPSIS
    Runs every *.Tests.ps1 file in this folder with Pester and exits non-zero when a
    test fails or the pinned Pester version is not installed.
    Kept ASCII-only so Windows PowerShell 5.1 parses it without a BOM.
#>

[CmdletBinding()]
param()

$ErrorActionPreference = 'Stop'

Import-Module Pester -RequiredVersion 5.9.2

$config = New-PesterConfiguration
$config.Run.Path = $PSScriptRoot
$config.Run.Exit = $true
$config.Output.Verbosity = 'Detailed'
Invoke-Pester -Configuration $config
