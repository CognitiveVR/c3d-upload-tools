#Requires -Modules @{ ModuleName = 'Pester'; ModuleVersion = '5.0.0'; MaximumVersion = '5.99.99' }

<#
.SYNOPSIS
    Offline Pester tests for Send-C3DHttpRequest, ConvertTo-C3DApiResponse, the
    Invoke-C3DApiRequest chain over them and the cmdlets that read its result. Requests go to an HttpListener on localhost,
    so real headers, bodies and status lines cross a socket and nothing leaves the machine.
    Kept ASCII-only so Windows PowerShell 5.1 parses it without a BOM.
#>

BeforeAll {
    # .NET sends localhost requests to a configured http_proxy unless told otherwise.
    # Saved first: AfterAll restores it even when a later line here fails.
    $originalProxy = [System.Net.WebRequest]::DefaultWebProxy
    [System.Net.WebRequest]::DefaultWebProxy = New-Object System.Net.WebProxy

    # Dot-sourced rather than imported: importing the module loads .env and a real key.
    . "$PSScriptRoot/../Private/Core/Write-C3DLog.ps1"
    . "$PSScriptRoot/../Private/Api/Set-C3DRequestHeaders.ps1"
    . "$PSScriptRoot/../Private/Api/Send-C3DHttpRequest.ps1"
    . "$PSScriptRoot/../Private/Api/New-C3DMultipartFormData.ps1"
    . "$PSScriptRoot/../Private/Api/Invoke-C3DApiRequest.ps1"
    Set-StrictMode -Version 3.0
    $script:VerboseMode = $false

    function Get-FreePort {
        $probe = New-Object System.Net.Sockets.TcpListener([System.Net.IPAddress]::Loopback, 0)
        $probe.Start()
        try { $probe.LocalEndpoint.Port } finally { $probe.Stop() }
    }

    function Start-FixtureServer {
        param([hashtable]$Routes)

        $listener = $null
        for ($attempt = 1; -not $listener; $attempt++) {
            $candidate = New-Object System.Net.HttpListener
            $baseUri = "http://localhost:$(Get-FreePort)"
            $candidate.Prefixes.Add("$baseUri/")
            try { $candidate.Start(); $listener = $candidate } catch { if ($attempt -ge 5) { throw } }
        }

        $requests = [System.Collections.ArrayList]::Synchronized((New-Object System.Collections.ArrayList))
        $worker = [powershell]::Create()
        $null = $worker.AddScript({
            param($Listener, $Routes, $Requests)
            $unanswered = New-Object System.Collections.ArrayList
            while ($Listener.IsListening) {
                try { $context = $Listener.GetContext() } catch { return }
                try {
                    $body = New-Object System.IO.MemoryStream
                    $context.Request.InputStream.CopyTo($body)
                    $null = $Requests.Add([PSCustomObject]@{
                        Method        = $context.Request.HttpMethod
                        Path          = $context.Request.RawUrl
                        UserAgent     = $context.Request.UserAgent
                        ContentType   = $context.Request.ContentType
                        Authorization = $context.Request.Headers['Authorization']
                        Custom        = $context.Request.Headers['X-Fixture']
                        Body          = $body.ToArray()
                    })
                    $route = $Routes[$context.Request.Url.AbsolutePath]
                    if ($route.NoResponse) { $null = $unanswered.Add($context); continue }
                    $context.Response.StatusCode = $route.Status
                    $context.Response.StatusDescription = $route.Reason
                    $bytes = [System.Text.Encoding]::UTF8.GetBytes($route.Body)
                    $context.Response.ContentLength64 = $bytes.Length
                    $context.Response.OutputStream.Write($bytes, 0, $bytes.Length)
                    $context.Response.Close()
                } catch {
                    $context.Response.Abort()
                }
            }
        }).AddArgument($listener).AddArgument($Routes).AddArgument($requests)
        $null = $worker.BeginInvoke()

        [PSCustomObject]@{ BaseUri = $baseUri; Requests = $requests; Listener = $listener; Worker = $worker }
    }

    # Reasons differ from the standard phrases to show they come from the status line.
    $accented = 'caf' + [char]0xE9
    $longBody = 'x' * 2500
    $sceneId = '70c4f65a-fbe8-4ad5-8d1c-7670798969e9'
    $missingSceneId = '11111111-1111-4111-8111-111111111111'
    $brokenSceneId = '22222222-2222-4222-8222-222222222222'
    $routes = @{
        '/ok'           = @{ Status = 200; Reason = 'OK'; Body = "{`"name`":`"$accented`"}" }
        '/created'      = @{ Status = 201; Reason = 'Fixture Created'; Body = 'new-id' }
        '/unauthorized' = @{ Status = 401; Reason = 'Fixture Unauthorized'; Body = 'key expired' }
        '/missing'      = @{ Status = 404; Reason = 'Fixture Missing'; Body = $longBody }
        '/broken'       = @{ Status = 500; Reason = 'Fixture Broken'; Body = 'stack trace' }
        '/unavailable'  = @{ Status = 503; Reason = 'Fixture Unavailable'; Body = '' }
        '/silent'       = @{ NoResponse = $true }
    }
    foreach ($environment in 'dev', 'prod') {
        # The latest version is neither first, last nor the highest id.
        $routes["/$environment/scenes/$sceneId"] = @{ Status = 200; Reason = 'OK'; Body = '{"versions":[{"id":12,"versionNumber":1},{"id":11,"versionNumber":3},{"id":13,"versionNumber":2}]}' }
        $routes["/$environment/versions/11/objects"] = @{ Status = 200; Reason = 'OK'; Body = '[{"sdkId":"a","meshName":"box","name":"Box"},{"sdkId":"b","meshName":"cup","name":"Cup"}]' }
        $routes["/$environment/scenes/$missingSceneId"] = @{ Status = 404; Reason = 'Fixture Missing'; Body = '{"error":"no scene"}' }
        $routes["/$environment/scenes/$brokenSceneId"] = @{ Status = 200; Reason = 'OK'; Body = '{"versions":[{"id":14,"versionNumber":1}]}' }
        $routes["/$environment/versions/14/objects"] = @{ Status = 500; Reason = 'Fixture Broken'; Body = '{"error":"no objects"}' }
        $routes["/$environment/objects/$sceneId"] = @{ Status = 201; Reason = 'Fixture Created'; Body = '' }
        $routes["/$environment/objects/$brokenSceneId"] = @{ Status = 400; Reason = 'Fixture Rejected'; Body = 'manifest rejected' }
    }
    $server = Start-FixtureServer -Routes $routes
}

AfterAll {
    [System.Net.WebRequest]::DefaultWebProxy = $originalProxy
    if ($server) {
        $server.Listener.Close()
        $server.Worker.Dispose()
    }
}

Describe 'Send-C3DHttpRequest over <Transport>' -ForEach @(
    @{ Transport = 'WebClient'; UseWebClient = $true }
    @{ Transport = 'HttpWebRequest'; UseWebClient = $false }
) {
    BeforeAll {
        # All 256 byte values, so any text conversion of the body corrupts it.
        $binaryBody = [byte[]](0..255)
        $common = @{
            Method         = 'POST'
            Body           = $binaryBody
            ContentType    = 'application/x-fixture'
            ApiKey         = 'fixture-key'
            TimeoutSeconds = 30
            UseWebClient   = $UseWebClient
        }
    }

    BeforeEach {
        $server.Requests.Clear()
        Mock Write-C3DLog { }
    }

    It 'returns the status, UTF-8 body and headers of a 200' {
        $response = Send-C3DHttpRequest -Uri "$($server.BaseUri)/ok" @common

        @($response).Count | Should -Be 1
        $response.StatusCode | Should -Be 200
        $response.StatusCode | Should -BeOfType [int]
        $response.Content | Should -BeExactly "{`"name`":`"$accented`"}"
        $response.StatusDescription | Should -BeExactly 'OK'
        $response.Headers | Should -BeOfType [hashtable]
    }

    It 'sends the method, URL, credentials, content type and body unchanged' {
        $null = Send-C3DHttpRequest -Uri "$($server.BaseUri)/ok?version=3" @common

        $server.Requests.Count | Should -Be 1
        $sent = $server.Requests[0]
        $sent.Method | Should -BeExactly 'POST'
        $sent.Path | Should -BeExactly '/ok?version=3'
        $sent.Authorization | Should -BeExactly 'APIKEY:DEVELOPER fixture-key'
        $sent.ContentType | Should -BeExactly 'application/x-fixture'
        [System.BitConverter]::ToString($sent.Body) | Should -BeExactly ([System.BitConverter]::ToString($binaryBody))
    }

    It 'sends the User-Agent and custom headers' {
        $headers = @{ 'User-Agent' = 'C3DUploadTools-PowerShell/1.0'; 'X-Fixture' = 'custom-value' }
        $null = Send-C3DHttpRequest -Uri "$($server.BaseUri)/ok" -Headers $headers @common

        $server.Requests[0].UserAgent | Should -BeExactly 'C3DUploadTools-PowerShell/1.0'
        $server.Requests[0].Custom | Should -BeExactly 'custom-value'
    }

    It 'returns the status, reason and whole body of a <Status>' -ForEach @(
        @{ Status = 401; Path = '/unauthorized'; Reason = 'Fixture Unauthorized'; Length = 11 }
        @{ Status = 404; Path = '/missing'; Reason = 'Fixture Missing'; Length = 2500 }
        @{ Status = 500; Path = '/broken'; Reason = 'Fixture Broken'; Length = 11 }
        @{ Status = 503; Path = '/unavailable'; Reason = 'Fixture Unavailable'; Length = 0 }
    ) {
        $response = Send-C3DHttpRequest -Uri "$($server.BaseUri)$Path" @common

        @($response).Count | Should -Be 1
        $response.StatusCode | Should -Be $Status
        $response.StatusDescription | Should -BeExactly $Reason
        $response.Content | Should -BeOfType [string]
        $response.Content.Length | Should -Be $Length
        $response.Headers | Should -BeOfType [hashtable]
        Should -Invoke Write-C3DLog -ParameterFilter { $Level -eq 'Error' -and $Message -match "HTTP $Status" }
    }

    It 'returns the error body text' {
        $response = Send-C3DHttpRequest -Uri "$($server.BaseUri)/unauthorized" @common
        $response.Content | Should -BeExactly 'key expired'
    }

    It 'throws the WebException when nothing is listening' {
        $caught = $null
        try { $null = Send-C3DHttpRequest -Uri "http://localhost:$(Get-FreePort)/" @common } catch { $caught = $_.Exception }

        $caught | Should -BeOfType [System.Net.WebException]
        $caught.Response | Should -BeNullOrEmpty
        $caught.Message | Should -Match 'refused|unable to connect'
    }
}

Describe 'Send-C3DHttpRequest over HttpWebRequest only' {
    BeforeEach {
        $server.Requests.Clear()
        Mock Write-C3DLog { }
    }

    It 'returns the status line of a 2xx other than 200' {
        $response = Send-C3DHttpRequest -Uri "$($server.BaseUri)/created" -Method POST -Body 'new' -ApiKey 'fixture-key'
        $response.StatusCode | Should -Be 201
        $response.StatusDescription | Should -BeExactly 'Fixture Created'
    }

    It 'sends a GET without a body by default' {
        $null = Send-C3DHttpRequest -Uri "$($server.BaseUri)/ok" -ApiKey 'fixture-key'
        $server.Requests[0].Method | Should -BeExactly 'GET'
        $server.Requests[0].Body.Length | Should -Be 0
    }

    It 'sends a string body as UTF-8 JSON' {
        $null = Send-C3DHttpRequest -Uri "$($server.BaseUri)/ok" -Method PUT -Body $accented -ApiKey 'fixture-key'
        $server.Requests[0].Method | Should -BeExactly 'PUT'
        $server.Requests[0].ContentType | Should -BeExactly 'application/json'
        [System.Text.Encoding]::UTF8.GetString($server.Requests[0].Body) | Should -BeExactly $accented
    }

    It 'serializes an object body to JSON' {
        $null = Send-C3DHttpRequest -Uri "$($server.BaseUri)/ok" -Method POST -Body @{ a = @{ b = 1 } } -ApiKey 'fixture-key'
        $sent = [System.Text.Encoding]::UTF8.GetString($server.Requests[0].Body) | ConvertFrom-Json
        $sent.a.b | Should -Be 1
    }

    It 'throws a timeout after TimeoutSeconds without a response' {
        # Without TimeoutSeconds, .NET gives up after its own 100 seconds with the same exception.
        $caught = $null
        $timer = [System.Diagnostics.Stopwatch]::StartNew()
        try { $null = Send-C3DHttpRequest -Uri "$($server.BaseUri)/silent" -ApiKey 'fixture-key' -TimeoutSeconds 1 } catch { $caught = $_.Exception }
        $caught | Should -BeOfType [System.Net.WebException]
        $caught.Status | Should -Be ([System.Net.WebExceptionStatus]::Timeout)
        $timer.Elapsed.TotalSeconds | Should -BeGreaterOrEqual 0.9
        $timer.Elapsed.TotalSeconds | Should -BeLessThan 30
    }
}

Describe 'Invoke-C3DApiRequest over <Transport>' -ForEach @(
    @{ Transport = 'WebClient'; Multipart = $true }
    @{ Transport = 'HttpWebRequest'; Multipart = $false }
) {
    BeforeAll {
        if ($Multipart) {
            $model = Join-Path $TestDrive 'scene.bin'
            $settings = Join-Path $TestDrive 'settings.json'
            [System.IO.File]::WriteAllBytes($model, [byte[]](0..255))
            [System.IO.File]::WriteAllText($settings, '{"scale":1}')
            $payload = @{ FormData = @{ model = $model; config = $settings } }
        } else {
            $payload = @{ Body = '{"a":1}' }
        }
    }

    BeforeEach {
        $server.Requests.Clear()
        Mock Write-C3DLog { }
        Mock Write-Progress { }
    }

    It 'maps a 200 to Success with the content in Body' {
        $result = Invoke-C3DApiRequest -Uri "$($server.BaseUri)/ok" -Method POST -ApiKey 'fixture-key' @payload

        @($result).Count | Should -Be 1
        $result.Success | Should -BeTrue
        $result.StatusCode | Should -Be 200
        $result.Body | Should -BeExactly "{`"name`":`"$accented`"}"
        $result.Error | Should -BeNullOrEmpty
    }

    It 'sends the method, key, headers and payload' {
        $null = Invoke-C3DApiRequest -Uri "$($server.BaseUri)/ok" -Method PUT -ApiKey 'fixture-key' -Headers @{ 'X-Fixture' = 'custom-value' } @payload

        $sent = $server.Requests[0]
        $sent.Method | Should -BeExactly 'PUT'
        $sent.Authorization | Should -BeExactly 'APIKEY:DEVELOPER fixture-key'
        $sent.UserAgent | Should -BeExactly 'C3DUploadTools-PowerShell/1.0'
        $sent.Custom | Should -BeExactly 'custom-value'

        # Latin-1 maps each byte to one character. Compared as hex, because string
        # comparison ignores control characters.
        $latin1 = [System.Text.Encoding]::GetEncoding(28591)
        if ($Multipart) {
            $sent.ContentType | Should -Match '^multipart/form-data; boundary=\S+$'
            $boundary = $sent.ContentType -replace '^.*boundary=', ''
            $expected = ''
            foreach ($field in $payload.FormData.Keys) {
                $file = $payload.FormData[$field]
                $expected += "--$boundary`r`n"
                $expected += "Content-Disposition: form-data; name=`"$field`"; filename=`"$(Split-Path $file -Leaf)`"`r`n"
                $expected += "Content-Type: application/octet-stream`r`n`r`n"
                $expected += $latin1.GetString([System.IO.File]::ReadAllBytes($file)) + "`r`n"
            }
            $expected += "--$boundary--`r`n"
        } else {
            $sent.ContentType | Should -BeExactly 'application/json'
            $expected = '{"a":1}'
        }
        [System.BitConverter]::ToString($sent.Body) | Should -BeExactly ([System.BitConverter]::ToString($latin1.GetBytes($expected)))
    }

    It 'passes TimeoutSeconds on' {
        Mock Send-C3DHttpRequest { [PSCustomObject]@{ StatusCode = 200; Content = ''; Headers = @{}; StatusDescription = 'OK' } }
        $null = Invoke-C3DApiRequest -Uri "$($server.BaseUri)/ok" -Method POST -ApiKey 'fixture-key' -TimeoutSeconds 7 @payload
        Should -Invoke Send-C3DHttpRequest -Times 1 -Exactly -ParameterFilter { $TimeoutSeconds -eq 7 }
    }

    It 'maps an HTTP error to a failure that keeps the body and reason' {
        $result = Invoke-C3DApiRequest -Uri "$($server.BaseUri)/unauthorized" -Method POST -ApiKey 'fixture-key' @payload

        $result.Success | Should -BeFalse
        $result.StatusCode | Should -Be 401
        $result.Body | Should -BeExactly 'key expired'
        $result.Error | Should -BeExactly 'HTTP 401: Fixture Unauthorized'
    }

    It 'maps a transport error to a failure that carries its message' {
        $result = Invoke-C3DApiRequest -Uri "http://localhost:$(Get-FreePort)/" -Method POST -ApiKey 'fixture-key' @payload

        $result.Success | Should -BeFalse
        $result.StatusCode | Should -BeNullOrEmpty
        $result.Body | Should -BeNullOrEmpty
        $result.Error | Should -Match 'refused|unable to connect'
    }
}

Describe 'Cmdlets over the HTTP layer' {
    BeforeAll {
        $originalKey = $env:C3D_DEVELOPER_API_KEY
        $env:C3D_DEVELOPER_API_KEY = 'offline-test-key-not-a-real-key'
        Push-Location $TestDrive

        . "$PSScriptRoot/../Private/Validation/Test-C3DApiKey.ps1"
        . "$PSScriptRoot/../Private/Validation/Test-C3DUuidFormat.ps1"
        . "$PSScriptRoot/../Private/Validation/Test-C3DFileSystem.ps1"
        . "$PSScriptRoot/../Public/Get-C3DObjects.ps1"
        . "$PSScriptRoot/../Public/Upload-C3DObjectManifest.ps1"
        # Replaces the real function, which is never loaded, so no gateway URL can be built.
        function Get-C3DApiUrl { param($Environment, $Endpoint) "$($server.BaseUri)/$Environment/$Endpoint" }

        $manifest = '{"objects":[{"id":"a","mesh":"box"}]}'
        foreach ($id in $sceneId, $brokenSceneId) {
            Set-Content -Path "${id}_object_manifest.json" -Value $manifest -NoNewline
        }
    }

    AfterAll {
        Pop-Location
        $env:C3D_DEVELOPER_API_KEY = $originalKey
    }

    BeforeEach {
        $server.Requests.Clear()
        Mock Write-C3DLog { }
        Mock Write-Progress { }
        Mock Write-Host { }
    }

    It 'Get-C3DObjects reads the objects of the latest version from <_>' -ForEach 'dev', 'prod' {
        $objects = @(Get-C3DObjects -SceneId $sceneId -Environment $_ | ForEach-Object { $_ })

        $objects.name | Should -Be @('Box', 'Cup')
        $server.Requests.Method | Should -Be @('GET', 'GET')
        $server.Requests.Path | Should -Be @("/$_/scenes/$sceneId", "/$_/versions/11/objects")
        $server.Requests.Authorization | Should -Be (@('APIKEY:DEVELOPER offline-test-key-not-a-real-key') * 2)
    }

    It 'Get-C3DObjects reports the status and body when <Failing> fails' -ForEach @(
        @{ Failing = 'the scene request'; SceneVariable = 'missingSceneId'; Expected = '*HTTP 404: {"error":"no scene"}*' }
        @{ Failing = 'the objects request'; SceneVariable = 'brokenSceneId'; Expected = '*HTTP 500: {"error":"no objects"}*' }
    ) {
        $id = Get-Variable -Name $SceneVariable -ValueOnly
        { Get-C3DObjects -SceneId $id -Environment dev } | Should -Throw $Expected
    }

    It 'Upload-C3DObjectManifest posts the manifest file to <_>' -ForEach 'dev', 'prod' {
        $result = Upload-C3DObjectManifest -SceneId $sceneId -Environment $_

        $result.Success | Should -BeTrue
        $server.Requests.Count | Should -Be 1
        $sent = $server.Requests[0]
        $sent.Method | Should -BeExactly 'POST'
        $sent.Path | Should -BeExactly "/$_/objects/$sceneId"
        $sent.ContentType | Should -BeExactly 'application/json'
        $sent.Authorization | Should -BeExactly 'APIKEY:DEVELOPER offline-test-key-not-a-real-key'
        [System.Text.Encoding]::UTF8.GetString($sent.Body) | Should -BeExactly $manifest
    }

    It 'Upload-C3DObjectManifest reports the body of a rejected upload' {
        { Upload-C3DObjectManifest -SceneId $brokenSceneId -Environment dev } | Should -Throw '*HTTP 400: manifest rejected*'
    }
}

Describe 'ConvertTo-C3DApiResponse' {
    BeforeAll {
        function New-HttpResponse {
            param($StatusCode, $Content = 'the body', $StatusDescription = 'Reason')
            [PSCustomObject]@{
                StatusCode        = $StatusCode
                Content           = $Content
                Headers           = @{ 'X-Fixture' = 'kept' }
                StatusDescription = $StatusDescription
            }
        }
    }

    BeforeEach { Mock Write-C3DLog { } }

    It 'moves Content to Body and keeps the rest of a success' {
        $http = New-HttpResponse 200
        $result = ConvertTo-C3DApiResponse -HttpResponse $http -TimingMs 42

        $result.Body | Should -BeExactly 'the body'
        $result.PSObject.Properties.Name | Should -Not -Contain 'Content'
        $result.StatusCode | Should -Be 200
        $result.Headers['X-Fixture'] | Should -BeExactly 'kept'
        $result.TimingMs | Should -Be 42
        $result.Success | Should -BeTrue
        $result.Error | Should -BeNullOrEmpty
        [object]::ReferenceEquals($result.RawResponse, $http) | Should -BeTrue
    }

    It 'sets Success to <Expected> for <StatusCode>' -ForEach @(
        @{ StatusCode = 199; Expected = $false }
        @{ StatusCode = 200; Expected = $true }
        @{ StatusCode = 299; Expected = $true }
        @{ StatusCode = 300; Expected = $false }
    ) {
        (ConvertTo-C3DApiResponse -HttpResponse (New-HttpResponse $StatusCode) -TimingMs 1).Success | Should -Be $Expected
    }

    It 'builds Error from the status line and logs guidance for <StatusCode>' -ForEach @(
        @{ StatusCode = 401; Guidance = 'C3D_DEVELOPER_API_KEY' }
        @{ StatusCode = 403; Guidance = 'permission' }
        @{ StatusCode = 404; Guidance = 'scene ID' }
        @{ StatusCode = 429; Guidance = 'wait' }
        @{ StatusCode = 500; Guidance = 'temporary' }
        @{ StatusCode = 502; Guidance = 'HTTP Error 502: Reason' }
    ) {
        $result = ConvertTo-C3DApiResponse -HttpResponse (New-HttpResponse $StatusCode) -TimingMs 1

        $result.Success | Should -BeFalse
        $result.Body | Should -BeExactly 'the body'
        $result.Error | Should -BeExactly "HTTP ${StatusCode}: Reason"
        Should -Invoke Write-C3DLog -ParameterFilter { $Level -eq 'Error' -and $Message -match $Guidance }
    }

    It 'mentions an expired key only when the 401 body does' {
        $null = ConvertTo-C3DApiResponse -HttpResponse (New-HttpResponse 401 'bad key') -TimingMs 1
        Should -Invoke Write-C3DLog -Times 0 -Exactly -ParameterFilter { $Message -match 'expired' }
        $null = ConvertTo-C3DApiResponse -HttpResponse (New-HttpResponse 401 'key expired') -TimingMs 1
        Should -Invoke Write-C3DLog -Times 1 -Exactly -ParameterFilter { $Level -eq 'Error' -and $Message -match 'expired' }
    }

    It 'prefers ErrorMessage, and accepts a response without a status or body' {
        $result = ConvertTo-C3DApiResponse -HttpResponse (New-HttpResponse $null $null $null) -TimingMs 1 -ErrorMessage 'no route'

        $result.Success | Should -BeFalse
        $result.StatusCode | Should -BeNullOrEmpty
        $result.Error | Should -BeExactly 'no route'
    }
}
