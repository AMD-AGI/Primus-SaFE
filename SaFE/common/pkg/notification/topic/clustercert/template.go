/*
 * Copyright (C) 2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package clustercert

const emailTemplate = `<!DOCTYPE html>
<html>
  <head>
    <meta charset="UTF-8" />
    <title>Cluster Client Certificate</title>
  </head>
  <body style="font-family: Arial, sans-serif; background-color: #f7f9fc; margin: 0; padding: 0;">
    <table width="100%" cellpadding="0" cellspacing="0" style="max-width: 600px; margin: 30px auto; background-color: #ffffff; border-radius: 10px;">
      <tr>
        <td style="background-color: #c05621; color: #ffffff; padding: 16px 24px; border-top-left-radius: 10px; border-top-right-radius: 10px;">
          <h2 style="margin: 0;">Cluster Client Certificate</h2>
        </td>
      </tr>
      <tr>
        <td style="padding: 24px;">
          <p>Hello,</p>
          <p>SaFE could not refresh the client certificate it uses for the cluster below. Once the certificate is no longer valid, SaFE cannot manage the cluster or dispatch workloads to it.</p>
          <p>Renew the admin kubeconfig on a control plane node of the cluster. SaFE reads it again within an hour.</p>
          <table cellpadding="6" cellspacing="0" width="100%" style="border-collapse: collapse; margin-top: 10px;">
            <tr>
              <td width="120" style="color: #555; font-weight: bold;">Cluster</td>
              <td>{{.Cluster}}</td>
            </tr>
            <tr>
              <td style="color: #555; font-weight: bold;">Valid Until</td>
              <td>{{if .ValidUntil}}{{.ValidUntil}}{{else}}The stored certificate cannot be read{{end}}</td>
            </tr>
            {{if .Reason}}
            <tr>
              <td style="color: #555; font-weight: bold;">Reason</td>
              <td>{{.Reason}}</td>
            </tr>
            {{end}}
          </table>
        </td>
      </tr>
    </table>
  </body>
</html>
`
